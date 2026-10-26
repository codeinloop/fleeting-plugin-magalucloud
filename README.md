# fleeting-plugin-magalucloud

English | [Português](README.pt-BR.md)

A [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugin that lets GitLab Runner create and delete virtual machines on [Magalu Cloud](https://docs.magalu.cloud/docs/computing/virtual-machine/overview) on demand. It works with the [Docker Autoscaler](https://docs.gitlab.com/runner/executors/docker_autoscaler/) and [Instance](https://docs.gitlab.com/runner/executors/instance/) executors.

A small runner manager VM stays on all the time. The worker VMs exist only while there are jobs, or during the idle window you configure. Magalu bills VMs per second, so the cost follows the real usage.

> **Status: early releases (0.x).** Releases, with their notes, are on the [Releases page](https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/releases). Expect changes while the version is 0.x.
>
> **Support is best-effort.** There is no SLA. Issues and merge requests are handled when the maintainer can.

## Contents

- [Requirements](#requirements)
- [Installation](#installation)
- [Configuration](#configuration)
- [Example runner configuration](#example-runner-configuration)
- [API key](#api-key)
- [Recommended topology](#recommended-topology)
- [How instances are managed](#how-instances-are-managed)
- [Cost notes](#cost-notes)
- [Known limitations](#known-limitations)
- [Troubleshooting](#troubleshooting)
- [Contributing](#contributing)
- [License](#license)

## Requirements

- GitLab Runner **18.4.0** or newer.
- The Docker Autoscaler or the Instance executor.
- Linux workers, reached over SSH only. The reference worker is Ubuntu 24.04 with Docker.
- IPv4 egress from the workers, through a public IP or a [NAT gateway](https://docs.magalu.cloud/docs/network/additional-explanations/natgw). `registry.gitlab.com` and `registry-1.docker.io` have no IPv6 address, so IPv6-only workers cannot pull images.
- A Magalu Cloud account, an [API key](#api-key), a VPC, a security group and an SSH key registered in the account.

## Installation

Install the plugin on the runner manager with `gitlab-runner fleeting install`. The plugin is distributed as an OCI artifact (see the [fleeting plugin docs](https://docs.gitlab.com/runner/fleet_scaling/fleeting/)):

```
registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud
```

Reference it in `[runners.autoscaler]` with a version constraint:

```toml
[runners.autoscaler]
  plugin = "registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud:<version-constraint>"
```

Then run `gitlab-runner fleeting install`. `<version-constraint>` is a version such as `0.1`, the latest 0.1.x, or `0.1.0`, exactly that one. The versions are listed on the [Releases page](https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/releases).

## Configuration

The plugin reads the `[runners.autoscaler.plugin_config]` block. `Init` validates the local checks (the keys in the table below) all at once and reports every problem together, so a bad config fails at startup, not at the first job. The connector checks run after them. The remote checks (machine type, image, SSH key) run last and stop at the first failure.

| Key | Type | Required | Default | Description |
|---|---|---|---|---|
| `name` | string | yes | none | Group name. It is the prefix of the VM names (`<name>-<8 hex>`) and part of the group label `fleeting-group-<name>`. Must match `^[a-z0-9]([a-z0-9-]{0,46}[a-z0-9])?$`. **Must be unique per Magalu tenant**: the plugin cannot detect two configs with the same name, and their VMs would be indistinguishable. |
| `region` | string | no | `br-se1` | `br-se1` or `br-ne1`. One region per runner config. |
| `api_key` | string | no* | none | Magalu API key. *Required unless the `MGC_API_KEY` environment variable is set. The config key wins when both are set. Never logged. Prefer the environment variable so the key stays out of `config.toml`. |
| `machine_type` | string | yes | none | Machine type name, for example a BV type ([instance types](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/instance-types)). Checked at `Init`. |
| `image` | string | yes | none | Image name. Checked at `Init`. A public image is the safe choice. Whether creation resolves a **custom** image by name is not confirmed yet (see [Known limitations](#known-limitations)). |
| `snapshot_id` | string | no | none | **Not supported yet.** Setting it (any value) makes `Init` fail instead of being ignored. Use `image`. |
| `availability_zone` | string | no | empty | Availability zone. Empty lets Magalu choose. |
| `vpc_id` | string | no | empty | VPC. Empty uses the default VPC. |
| `subnet_id` | string | no | empty | Subnet of the VPC. |
| `security_group_ids` | list of strings | no | empty | Security groups of the primary network interface. |
| `associate_public_ip` | bool | no | `false` | Creates a public IPv4 per VM. Leave it `false` when workers have egress through a NAT gateway. The plugin always sends the value explicitly because the API would otherwise assume `true`. |
| `ssh_key_name` | string | yes | none | Name of an SSH key already registered in the account. The plugin does not register keys. |
| `user_data_file` | string | no | empty | Path of a cloud-init file on the manager. The plugin reads it and sends it base64-encoded. The encoded size must be at most 65000 characters, checked at `Init`. The content is never logged. |
| `labels` | list of strings | no | empty | Extra labels. Each must use only lowercase letters, digits and hyphens, have 1 to 63 characters, start and end with a letter or digit, be unique, and **must not start with the reserved prefix `fleeting-group-`**. The Magalu API refuses a VM whose labels have other characters, such as `=`, `:`, `/`, `.`, `_`, upper case or accented letters, so `Init` refuses them too. The group label `fleeting-group-<name>` already follows this rule, because `name` does. |
| `max_size` | int | yes | none | Maximum number of VMs, from the plugin's point of view. It becomes the plugin's `MaxSize`. Between 1 and 4294967295. See [the two caps](#the-two-caps). |
| `creation_timeout` | string | no | `5m` | Time a VM may take to become ready, as a Go duration (for example `90s`, `10m`). Must be greater than zero. |

### The two caps

`max_size` is the cap the plugin declares. `max_instances` in `[runners.autoscaler]` is the cap the runner applies, and `0` means unlimited. **The effective limit is the smaller of the two.** Set `max_instances` explicitly, equal to or lower than `max_size`. `Init` logs `max_size` at startup so you can check it.

### Connector requirements

The plugin does not guess how to log in. Set these in `[runners.autoscaler.connector_config]`:

| Key | Requirement |
|---|---|
| `username` | **Required.** The default user varies by image ([default users](https://docs.magalu.cloud/docs/computing/images/tutorials/default-username)). `Init` fails when it is empty. |
| `use_static_credentials` | Must be `true`, together with `key_path` pointing to the private key on the manager. |
| `key_path` | Path of the private key that matches `ssh_key_name`. |
| `protocol` | Empty means `ssh`. Any other value makes `Init` fail. |
| `use_external_addr` | `false` (default) connects over the private IP, which is recommended. |

When you leave them empty, the plugin fills in `os = "linux"`, `arch = "amd64"`, `protocol = "ssh"` and the SSH port 22.

## Example runner configuration

The full file is [`docs/examples/config.toml`](docs/examples/config.toml). It follows the [Docker Autoscaler docs](https://docs.gitlab.com/runner/executors/docker_autoscaler/) and the [advanced configuration reference](https://docs.gitlab.com/runner/configuration/advanced-configuration/).

```toml
# Example GitLab Runner config.toml for fleeting-plugin-magalucloud.
# Every value in <angle brackets> is a placeholder: replace it with your own.

concurrent = 10

[[runners]]
  name = "magalu-autoscaler"
  url = "https://gitlab.example.com"
  token = "<runner-authentication-token>"
  executor = "docker-autoscaler"

  # Required for this plugin. Without it the runner does not health-check an
  # instance before handing it a job, so a worker that was stopped or broke in
  # the console can still receive a job.
  [runners.feature_flags]
    FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true

  [runners.docker]
    image = "alpine:latest"

  [runners.autoscaler]
    plugin = "registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud:<version-constraint>"
    capacity_per_instance = 1
    max_use_count = 1

    # The effective cap is the smaller of this value and plugin_config.max_size.
    # Set it explicitly (0 means unlimited) and keep it <= max_size.
    max_instances = 5

    # Replace a worker after this many consecutive failed heartbeats.
    failure_threshold = 3

    # Delete every worker when the runner shuts down.
    delete_instances_on_shutdown = true

    # Wait for cloud-init (for example the Docker install) before the first job.
    # `cloud-init status` exits 2 when cloud-init finished with recoverable
    # errors (for example deprecated keys). Accept 2: if this command fails the
    # runner removes the instance, and a loop of create and delete costs money.
    instance_ready_command = "cloud-init status --wait || [ $? -eq 2 ]"

    # Beta (GitLab Runner feature). Keeps existing instances when the runner
    # restarts. Without it the runner removes them on startup.
    [runners.autoscaler.state_storage]
      enabled = true

    [runners.autoscaler.connector_config]
      protocol = "ssh"                      # the only protocol supported
      username = "<image-default-username>" # required, the plugin does not guess it
      use_static_credentials = true
      key_path = "/etc/gitlab-runner/ssh/<private-key-file>"
      use_external_addr = false             # connect over the private IP

    [runners.autoscaler.plugin_config]
      name = "ci-workers"                   # unique per tenant
      region = "br-se1"
      # api_key = "<api-key>"               # or export MGC_API_KEY on the manager
      machine_type = "<machine-type>"
      image = "<image-name>"
      ssh_key_name = "<registered-ssh-key-name>"
      vpc_id = "<vpc-id>"
      subnet_id = "<subnet-id>"
      security_group_ids = ["<security-group-id>"]
      # false needs a NAT gateway for IPv4 egress, or the workers cannot pull images.
      associate_public_ip = false
      user_data_file = "/etc/gitlab-runner/cloud-init.yaml"
      labels = ["team-ci"]
      max_size = 5
      creation_timeout = "5m"

    # Default: scale to zero, and keep a short idle time because billing is per second.
    [[runners.autoscaler.policy]]
      idle_count = 0
      idle_time = "2m"

    # Working hours: keep one warm worker.
    [[runners.autoscaler.policy]]
      periods = ["* 8-18 * * mon-fri"]
      timezone = "America/Sao_Paulo"
      idle_count = 1
      idle_time = "5m"
```

Points to note:

- **`FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` is required.** It defaults to `false` in the runner ([feature flags](https://docs.gitlab.com/runner/configuration/feature-flags/)). Without it the runner does not check an instance before it hands it a job. A worker stopped or broken in the console would keep receiving jobs.
- `failure_threshold` is how many consecutive failed heartbeats the runner tolerates before it replaces the instance.
- **How `Heartbeat` reports errors.** It fails only on positive evidence that the VM is bad: the VM no longer exists, it is outside the group, or it is anything other than `running` with status `completed`. That includes errors, stopped and suspended VMs, and operations still in progress (rebooting, retyping, stopping, network interface changes), not only errors. Transient API or network errors (5xx, 429, timeouts) return healthy and log a warning, because the runner counts any heartbeat error toward `failure_threshold` and would replace healthy VMs. The same applies to 400, 401, 403 and empty responses. With a revoked API key, `Heartbeat` passes but `Update` fails, and the runner's own SSH check still applies.
- The policy keeps `idle_count = 0` outside working hours and a short `idle_time`, which suits per-second billing.
- `instance_ready_command` waits for cloud-init, so the first job does not start before Docker is installed. `cloud-init status` exits 2 when cloud-init finishes with recoverable errors ([cloud-init docs](https://cloudinit.readthedocs.io/en/latest/)), so the example accepts exit code 2. If the ready command fails, the runner removes the instance, which can become a create and delete loop that costs money. A pre-built image makes this shorter.
- `delete_instances_on_shutdown` is up to the runner. The plugin's `Shutdown` never deletes VMs by itself.
- `state_storage` is **Beta** in GitLab Runner. Without it, the runner removes existing fleeting instances when it starts. With `enabled = true` it keeps them.

## API key

Create an API key used only by this plugin, with an expiry date and only the products it needs ([good practices](https://docs.magalu.cloud/docs/account-management/turia/turia-iam/organization/additional-explanations/api-keys-good-practice), [creating a key](https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key)). An API key is per tenant and has no per-resource permission, so the plugin's group filter is the only barrier between it and the other VMs in the account.

Scopes, how the Magalu console labels them when you create the key, and why the plugin needs them:

| Scope | Console label | Used for |
|---|---|---|
| `virtual-machine.read` | "Permissão para leitura de virtual machines" | List and read instances, machine types, images and boot logs. |
| `virtual-machine.write` | "Permissão para criação de virtual machines" | Create and delete instances. |
| `network.read` | "Permissão para leitura de network" | List public IPs, to find the ones left behind by deleted VMs. |
| `network.write` | "Permissão para criação de network" | Delete those leaked public IPs. Without the Network scopes, the leaked-IP cleanup only logs a warning and the address stays in the account. |
| `gdb:ssh-pkey-r` | "SSH Public Keys Read" | Check at `Init` that `ssh_key_name` exists. |

It is **unconfirmed** whether creating or deleting a VM with a public IP needs `network.write`.

At `Init` the plugin checks that `ssh_key_name` exists, using the global SSH key API. This check is best-effort. If the API answers 401 or 403, for example because the key lacks `gdb:ssh-pkey-r`, the plugin logs a warning and continues. A key that is not found makes `Init` fail.

Use the value the console shows as **API Key**. The key pair also has a secret: pasting the secret instead gives a 403 that looks exactly like a missing scope.

Export the key on the manager instead of writing it in `config.toml`:

```
export MGC_API_KEY=<api-key>
```

## Recommended topology

- One small, always-on VM runs the runner manager and the plugin, inside the same VPC as the workers.
- The plugin creates the workers in that VPC and the runner connects to them over the **private IP**.
- A security group on the workers allows SSH **only from the manager** ([creating security groups](https://docs.magalu.cloud/docs/network/how-to/create-security-groups), [ports and security groups](https://docs.magalu.cloud/docs/network/additional-explanations/relation-ports-sg-vms)).
- Workers reach the internet over IPv4, through a public IP per VM or through a NAT gateway.
- The plugin only consumes IDs. It does not create the VPC, subnet, security group, NAT gateway or SSH key. Declare that base infrastructure with the [Magalu Terraform provider](https://registry.terraform.io/providers/MagaluCloud/mgc/latest/docs).
- Prefer a **pre-built custom image** with Docker installed (for example built with [Packer](https://docs.magalu.cloud/docs/computing/images/import-custom-images/automacao-com-packer-na-magalu-cloud)). It shortens the time to the first job. Check the custom image caveat in [Known limitations](#known-limitations) first. Snapshots as a source are not supported yet (see [Known limitations](#known-limitations)).

## How instances are managed

- Each VM is named `<name>-<8 hex>` and carries the label `fleeting-group-<name>`. The plugin lists, connects to and deletes only VMs that match **both** marks. A group `ci` never claims VMs of a group `ci-arm`.
- The instance ID is the VM UUID, not its name.
- A VM that is stopped, in error, or suspended is reported as running, and `Heartbeat` fails for it. The runner then replaces it, and the plugin deletes it. This relies on the feature flag above.
- A VM that does not become ready within `creation_timeout`, or that fails to create, is deleted by the plugin (see the two cases below). The plugin never reports a timeout state.
- **After a failed create, new creations pause for 1 minute.** A create the API refuses, or a VM that `Update` finds in a creation error, starts the pause, and each new failure restarts it. While it lasts, `Increase` creates nothing and returns an error that gives the time left; the runner asks again on its next cycle. The pause is fixed and not configurable. In our tests, when the tenant's instance limit was reached (10 VMs on our test account), Magalu accepted the create and the VM then failed asynchronously:
  - sometimes with a quota status: `creating_error_quota_instance`, slug `create_instance.quota.error`;
  - sometimes with a generic one: `creating_error`, slug `create_instance.error`. We saw this one when several creates were sent back to back.

  Either way, the plugin deletes the VM and pauses creations for 1 minute. Without the pause it would create, fail and delete a VM on every request of the runner. The limit depends on the account, so keep the runner's `max_instances` below the account's instance quota minus the VMs used elsewhere.
- A quota or capacity slug also stops the rest of that `Increase`. It returns how many VMs were accepted.
- `Decrease` deletes only VMs that belong to the group, and a VM that is already gone counts as success.
- `Decrease` also frees the public IPv4. Afterwards the plugin checks again that the address is gone. If it still exists, the plugin deletes it again, but only when the address matches the one recorded, it is not attached to any port, and it was created within 10 minutes (before or after) of the VM. Otherwise it leaves the address alone: it logs `public IP of deleted instance is now attached elsewhere, leaving it` at `info` when the address is attached to a port, and `unattached public IP of deleted instance has no comparable created_at, leaving it` or `unattached public IP with the address of a deleted instance was created at another time, leaving it` at `warn`. The list of pending addresses is kept in memory and is lost if the manager restarts.
- **A VM the plugin deleted itself** (creation error or creation timeout) is reported as `deleting` until it is gone. If that delete gets stuck, for example in `deleting_error`, the plugin re-issues the delete at most once every 60 seconds.
- **A VM the runner asked to delete with `Decrease`** that gets stuck in `deleting_error` is reported as `running`, and its `Heartbeat` fails. The runner retries `Decrease` on its own schedule. The 60 second plugin backoff does not apply to it.
- The plugin never calls Magalu's `suspend`.

## Cost notes

- Magalu bills VMs per second ([pricing](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)) and, today, does not bill stopped VMs. A suspended VM is billed ([terms of service, clause 1.1.8](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud)). The plugin never suspends, and it deletes workers instead of stopping them.
- Public IPv4, NAT gateway and egress traffic are free today, but Magalu says charging may start at any time ([network prices](https://docs.magalu.cloud/docs/network/prices)). The plugin asks Magalu to release the public IP of every VM it deletes, and it supports workers with no public IP. If an address is still there afterwards, the plugin deletes it only in the narrow case described under [How instances are managed](#how-instances-are-managed). Otherwise it leaves the address alone on purpose and logs it. The list of pending addresses is lost when the manager restarts, so check the account yourself after a restart.
- Each `Update` logs, at `info` level, the count and IDs of the VMs that carry the group label:
  `instance group inventory` with `count=<n> instances=<ids>`.
- When a VM is deleted, the plugin checks afterwards that its public IPv4 is gone (see [How instances are managed](#how-instances-are-managed)). Leaks show up as `warn` lines such as `deleted leaked public IP of a deleted instance` and `could not delete leaked public IP, will retry`.
- Log lines use hclog's default `key=value` format, so plain `grep` works. The plugin's log goes through the runner's log:

```
# inventory: how many group VMs exist, and which
journalctl -u gitlab-runner --no-pager | grep 'instance group inventory' | tail -n 1

# anything that may leak cost: public IP warnings and failed reads or deletes
journalctl -u gitlab-runner --no-pager | grep -E 'leaked public IP|public IP of deleted instance|unattached public IP|could not list public IPs to check the ones of deleted instances|could not read instance to delete|deleting instance failed'
```

`journalctl -u gitlab-runner` is the default log source for a package install under systemd. If your runner writes to a file instead, run the same `grep` on that file.

- Keep your own check too. A week of use should leave no orphan VM or IP in the account.

## Known limitations

- **No snapshot source.** `snapshot_id` is rejected. A VM restored from a snapshot does not inherit the labels of the VM the snapshot came from, and the restore request takes no labels, so the VM would lack the mark that keeps the plugin from touching other VMs. Use `image`.
- **Custom images are unconfirmed.** `Init` accepts a custom image name, but whether the API resolves a custom image by `image.name` at creation is not confirmed yet (to be tested against the real API). If creation fails with a custom image, use a public image and install Docker through `user_data_file`.
- **No Windows.** Workers are Linux over SSH only. WinRM is not supported.
- **No suspend or resume.** The plugin does not support them, and it never uses Magalu's `suspend`.
- **One region per runner config.** To use both regions, configure two runners with different `name` values.
- **Instance listing is filtered in the plugin.** The API only filters by name, and that filter is a case-insensitive substring match, so the plugin lists the whole tenant and filters by exact name pattern and label. Large tenants cost more API calls. The listing must be complete: a partial result is an error, not a shorter list.
- **Accepted residual risks.**
  - If a single VM has a malformed `created_at` or `updated_at` timestamp, the whole listing fails, and so does `Update` for the group, until the data is fixed. This comes from the Magalu Go SDK. No such data has been seen.
  - On a tenant with more than 1000 VMs, one VM deleted and another created between two listing pages can go unnoticed. The API has no cursor to prevent it.
  - If a creation error message echoes fewer than 10 consecutive bytes of your `user_data`, it is not redacted. Creation errors never carry the raw response body, only the status, slug and a cleaned message.
- **A VM that fails and disappears before the first `Update`** cannot be observed by the plugin.
- Magalu does not publish an API rate limit. A measurement got no 429 up to about 157 requests per second for 30 seconds, and the API sent no rate-limit headers. The plugin still limits its own reads to 5 requests per second, with a burst of 10.

## Troubleshooting

Plugin logs go through the runner's log. Use the group name to filter them.

| Symptom | What it means and what to do |
|---|---|
| `invalid plugin_config: ...` at startup | One or more keys are invalid. All problems are listed together. Fix them all, then restart. |
| `snapshot_id is not supported in this version, use image` | Remove `snapshot_id` and set `image`. |
| `name "..." must match ...` | Use lowercase letters, digits and hyphens, 1 to 48 characters, starting and ending with a letter or digit. |
| `labels[N] "..." must have only lowercase letters, digits and hyphens, and start and end with a letter or digit` | The Magalu API would refuse every VM with that label. Write it with lowercase letters, digits and hyphens, for example `env-prod` instead of `env=prod`. |
| `validating api_key: ... status 403` | The key lacks `virtual-machine.read`, or the value is not the API key: the key pair's secret gives the same 403. Copy the value shown as **API Key**. |
| `api_key is required: set it in plugin_config or in MGC_API_KEY` | Set the environment variable on the manager, or the config key. |
| `connector_config username is required` | Set `username` in `[runners.autoscaler.connector_config]`. |
| `connector_config protocol "..." is not supported, only "ssh"` | Use `protocol = "ssh"` or leave it empty. |
| `machine_type "..." not found in region ...` or `image "..." not found in region ...` | Check the name and the `region`. |
| `ssh_key_name "..." not found in the account` | Register the key in the Magalu console first. |
| warning `could not verify ssh_key_name, the API key lacks access to the SSH key API; continuing` | The key check got 401 or 403 and was skipped. The group still starts. See [API key](#api-key). |
| warning `a creation failed, pausing new creations; the tenant quota may be exhausted`, then `Increase` errors `creations are paused for ... after a creation failure` | A create failed, or a VM failed after being accepted. The warning names the VM, its status and `error_slug`, or the HTTP status and slug. In our tests, a tenant at its instance limit looked like this: the create was accepted, and the VM then failed in `creating_error_quota_instance` with `error_slug=create_instance.quota.error`, or, when several creates were sent back to back, in `creating_error` with `error_slug=create_instance.error`. The plugin deleted the failed VM and creates nothing for 1 minute. If it repeats, check the account's instance quota in the console, free VMs, or keep `max_instances` below the quota minus the VMs used elsewhere. |
| `creating instance failed` with `slug=create_error_quota_vcpu` (or another quota or capacity slug), followed by `quota or capacity exhausted, stopping the remaining creations` | Magalu refused to create a VM. The log carries the `slug` from the API. Raise the quota, pick another machine type or zone, or lower `max_size`. See [quota](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/quota) and [capacity](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity). The plugin stops the rest of that `Increase`, and `increase done` shows `requested` against `created`. New creations then pause for 1 minute, and the runner retries after that. A VM that fails after being accepted logs `instance creation failed, deleting it` with `error_slug` and `error_message`. |
| `instance did not become ready within creation_timeout, deleting it` | After `creation_timeout` the plugin logs this line with `init_logs`, the last lines (at most 50) of the VM's boot log, then deletes the VM. Lines that look like your API key or `user_data` appear as `[REDACTED]`. Read the cloud-init output for the cause ([boot log docs](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs)). While it deletes the VM, the plugin reports it as `deleting`, never `timeout`. If the boot log cannot be read, `could not read the boot log of a timed out instance` is logged first. |
| warning `instance has no created_at, creation_timeout cannot apply` | The VM is kept as creating and is not deleted, because the plugin needs positive evidence before it deletes. This should not happen with the real API. Report it if it does. |
| warning `instance has an unknown state or status literal, reporting it running` | The API returned a `state` or `status` the plugin does not know (both are in the line). The VM is treated as running and `Heartbeat` fails for it. Report the value. |
| warning `heartbeat could not read the instance, reporting it healthy` | A transient API or network error. No action is needed. If it repeats for every VM, check the API key and the connectivity of the manager. |
| warning `deleted leaked public IP of a deleted instance`, or `could not delete leaked public IP, will retry` | `Decrease` removed the VM but its public IP was still there. The first line means the plugin cleaned it up. The second means it will retry on the next `Update`. If it keeps failing, release the address in the console. Addresses attached to a port, or created at another time than the VM, are left alone on purpose (see the lines under [How instances are managed](#how-instances-are-managed)). The pending list is in memory, so a manager restart forgets it. |
| warning `refusing to delete an instance outside the group` | The runner asked to delete a VM that lacks the group name pattern or label. The plugin did not touch it. This is the group filter working. |
| Workers never receive jobs, or jobs go to a stopped VM | Check that `FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` is under `[runners.feature_flags]`. |
| Fewer workers than expected | Check the two caps: the smaller of `max_size` and `max_instances` wins. |
| Instances disappear when the runner restarts | Without `state_storage` (Beta) the runner removes existing instances on startup. |

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT. See [LICENSE](LICENSE) and [NOTICE](NOTICE). The code starts from the [DigitalOcean fleeting plugin](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean), also MIT, and keeps its copyright notice. The [mgc-sdk-go](https://github.com/MagaluCloud/mgc-sdk-go) library is [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0) and its attribution terms apply to binary distributions.
