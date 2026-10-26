# fleeting-plugin-magalucloud

[English](README.md) | Português

Um plugin do [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) que permite ao GitLab Runner criar e apagar máquinas virtuais na [Magalu Cloud](https://docs.magalu.cloud/docs/computing/virtual-machine/overview) sob demanda. Funciona com os executores [Docker Autoscaler](https://docs.gitlab.com/runner/executors/docker_autoscaler/) e [Instance](https://docs.gitlab.com/runner/executors/instance/).

Uma VM pequena de *runner manager* fica sempre ligada. As VMs de trabalho (*workers*) existem só enquanto há jobs, ou durante a janela de ociosidade que você configurar. A Magalu cobra VM por segundo, então o custo acompanha o uso real.

> **Status: primeiras releases (0.x).** As releases, com as notas de cada uma, estão na [página de Releases](https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/releases). Espere mudanças enquanto a versão for 0.x.
>
> **O suporte é *best-effort*.** Não há SLA. Issues e merge requests são tratadas quando o mantenedor puder.

## Conteúdo

- [Requisitos](#requisitos)
- [Instalação](#instalação)
- [Configuração](#configuração)
- [Exemplo de configuração do runner](#exemplo-de-configuração-do-runner)
- [API key](#api-key)
- [Topologia recomendada](#topologia-recomendada)
- [Como as instâncias são gerenciadas](#como-as-instâncias-são-gerenciadas)
- [Notas de custo](#notas-de-custo)
- [Limitações conhecidas](#limitações-conhecidas)
- [Troubleshooting](#troubleshooting)
- [Contribuindo](#contribuindo)
- [Licença](#licença)

## Requisitos

- GitLab Runner **18.4.0** ou mais novo.
- O executor Docker Autoscaler ou o Instance.
- Workers Linux, acessados só por SSH. O worker de referência é Ubuntu 24.04 com Docker.
- Saída IPv4 dos workers, por IP público ou por [NAT gateway](https://docs.magalu.cloud/docs/network/additional-explanations/natgw). `registry.gitlab.com` e `registry-1.docker.io` não têm endereço IPv6, então workers só com IPv6 não conseguem baixar imagens.
- Uma conta na Magalu Cloud, uma [API key](#api-key), uma VPC, um security group e uma chave SSH cadastrada na conta.

## Instalação

Instale o plugin no runner manager com `gitlab-runner fleeting install`. O plugin é distribuído como artefato OCI (veja a [documentação de plugins fleeting](https://docs.gitlab.com/runner/fleet_scaling/fleeting/)):

```
registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud
```

Referencie-o em `[runners.autoscaler]` com uma restrição de versão:

```toml
[runners.autoscaler]
  plugin = "registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud:<version-constraint>"
```

Depois rode `gitlab-runner fleeting install`. `<version-constraint>` é uma versão como `0.1`, a 0.1.x mais recente, ou `0.1.0`, exatamente essa. As versões estão na [página de Releases](https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/releases).

## Configuração

O plugin lê o bloco `[runners.autoscaler.plugin_config]`. O `Init` valida as checagens locais (as chaves da tabela abaixo) de uma vez e informa todos os problemas juntos, então uma configuração errada falha na inicialização, não no primeiro job. As checagens do conector rodam depois delas. As checagens remotas (tipo de máquina, imagem, chave SSH) rodam por último e param na primeira falha.

| Chave | Tipo | Obrigatória | Padrão | Descrição |
|---|---|---|---|---|
| `name` | string | sim | nenhum | Nome do grupo. É o prefixo dos nomes das VMs (`<name>-<8 hex>`) e parte da label do grupo `fleeting-group-<name>`. Deve casar com `^[a-z0-9]([a-z0-9-]{0,46}[a-z0-9])?$`. **Deve ser único por tenant da Magalu**: o plugin não detecta duas configurações com o mesmo nome, e as VMs delas seriam indistinguíveis. |
| `region` | string | não | `br-se1` | `br-se1` ou `br-ne1`. Uma região por configuração de runner. |
| `api_key` | string | não* | nenhum | API key da Magalu. *Obrigatória, a menos que a variável de ambiente `MGC_API_KEY` exista. A chave da configuração vale quando as duas existem. Nunca é logada. Prefira a variável de ambiente para manter a chave fora do `config.toml`. |
| `machine_type` | string | sim | nenhum | Nome do tipo de máquina, por exemplo um tipo BV ([tipos de instância](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/instance-types)). Conferido no `Init`. |
| `image` | string | sim | nenhum | Nome da imagem. Conferida no `Init`. Uma imagem pública é a escolha segura. Ainda não está confirmado se a criação resolve uma imagem **customizada** pelo nome (veja [Limitações conhecidas](#limitações-conhecidas)). |
| `snapshot_id` | string | não | nenhum | **Ainda não suportado.** Defini-lo (com qualquer valor) faz o `Init` falhar, em vez de ser ignorado. Use `image`. |
| `availability_zone` | string | não | vazio | Zona de disponibilidade. Vazio deixa a Magalu escolher. |
| `vpc_id` | string | não | vazio | VPC. Vazio usa a VPC padrão. |
| `subnet_id` | string | não | vazio | Sub-rede da VPC. |
| `security_group_ids` | lista de strings | não | vazio | Security groups da interface de rede primária. |
| `associate_public_ip` | bool | não | `false` | Cria um IPv4 público por VM. Deixe `false` quando os workers saem pela internet por um NAT gateway. O plugin sempre envia o valor de forma explícita, porque a API assumiria `true`. |
| `ssh_key_name` | string | sim | nenhum | Nome de uma chave SSH já cadastrada na conta. O plugin não cadastra chaves. |
| `user_data_file` | string | não | vazio | Caminho de um arquivo cloud-init no manager. O plugin lê o arquivo e o envia em base64. O tamanho depois de codificado deve ser de no máximo 65000 caracteres, conferido no `Init`. O conteúdo nunca é logado. |
| `labels` | lista de strings | não | vazio | Labels extras. Cada uma deve usar só letras minúsculas, dígitos e hífens, ter de 1 a 63 caracteres, começar e terminar com letra ou dígito, ser única, e **não pode começar com o prefixo reservado `fleeting-group-`**. A API da Magalu recusa uma VM cujas labels têm outros caracteres, como `=`, `:`, `/`, `.`, `_`, maiúsculas ou letras acentuadas, então o `Init` também recusa. A label do grupo `fleeting-group-<name>` já segue essa regra, porque `name` segue. |
| `max_size` | int | sim | nenhum | Número máximo de VMs, do ponto de vista do plugin. Vira o `MaxSize` do plugin. Entre 1 e 4294967295. Veja [os dois tetos](#os-dois-tetos). |
| `creation_timeout` | string | não | `5m` | Tempo que uma VM pode levar para ficar pronta, como duração do Go (por exemplo `90s`, `10m`). Deve ser maior que zero. |

### Os dois tetos

`max_size` é o teto que o plugin declara. `max_instances` em `[runners.autoscaler]` é o teto que o runner aplica, e `0` significa ilimitado. **O limite efetivo é o menor dos dois.** Defina `max_instances` de forma explícita, igual ou menor que `max_size`. O `Init` loga `max_size` na inicialização para você conferir.

### Requisitos do conector

O plugin não adivinha como fazer login. Defina em `[runners.autoscaler.connector_config]`:

| Chave | Requisito |
|---|---|
| `username` | **Obrigatória.** O usuário padrão varia por imagem ([usuários padrão](https://docs.magalu.cloud/docs/computing/images/tutorials/default-username)). O `Init` falha se estiver vazia. |
| `use_static_credentials` | Deve ser `true`, junto com `key_path` apontando para a chave privada no manager. |
| `key_path` | Caminho da chave privada que corresponde a `ssh_key_name`. |
| `protocol` | Vazio vale `ssh`. Qualquer outro valor faz o `Init` falhar. |
| `use_external_addr` | `false` (padrão) conecta pelo IP privado, o que é recomendado. |

Quando ficam vazios, o plugin preenche `os = "linux"`, `arch = "amd64"`, `protocol = "ssh"` e a porta SSH 22.

## Exemplo de configuração do runner

O arquivo completo é [`docs/examples/config.toml`](docs/examples/config.toml). Ele segue a [documentação do Docker Autoscaler](https://docs.gitlab.com/runner/executors/docker_autoscaler/) e a [referência de configuração avançada](https://docs.gitlab.com/runner/configuration/advanced-configuration/). Os comentários do arquivo estão em inglês.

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

Pontos de atenção:

- **`FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` é obrigatória.** O padrão no runner é `false` ([feature flags](https://docs.gitlab.com/runner/configuration/feature-flags/)). Sem ela, o runner não verifica uma instância antes de entregar um job a ela. Um worker desligado ou quebrado no console continuaria recebendo jobs.
- `failure_threshold` é quantos heartbeats seguidos podem falhar antes de o runner substituir a instância.
- **Como o `Heartbeat` reporta erros.** Ele só falha com evidência positiva de que a VM está ruim: a VM não existe mais, está fora do grupo, ou está em qualquer estado que não seja `running` com status `completed`. Isso inclui erros, VMs desligadas e suspensas, e operações ainda em andamento (reiniciando, redimensionando, desligando, mudanças de interface de rede), não só erros. Erros transitórios da API ou de rede (5xx, 429, timeouts) devolvem saudável e registram um aviso, porque o runner conta qualquer erro de heartbeat para o `failure_threshold` e substituiria VMs saudáveis. O mesmo vale para 400, 401, 403 e resposta vazia. Com uma API key revogada, o `Heartbeat` passa mas o `Update` falha, e a checagem SSH do próprio runner continua valendo.
- A policy mantém `idle_count = 0` fora do horário de trabalho e um `idle_time` curto, o que combina com a cobrança por segundo.
- `instance_ready_command` espera o cloud-init, para o primeiro job não começar antes de o Docker estar instalado. O `cloud-init status` sai com código 2 quando o cloud-init termina com erros recuperáveis ([documentação do cloud-init](https://cloudinit.readthedocs.io/en/latest/)), por isso o exemplo aceita o código 2. Se o comando de pronto falhar, o runner remove a instância, o que pode virar um laço de criar e apagar que custa dinheiro. Uma imagem pré-pronta encurta essa espera.
- `delete_instances_on_shutdown` é decisão do runner. O `Shutdown` do plugin nunca apaga VMs por conta própria.
- `state_storage` é **Beta** no GitLab Runner. Sem ele, o runner remove as instâncias fleeting existentes quando sobe. Com `enabled = true`, ele as mantém.

## API key

Crie uma API key usada só por este plugin, com data de expiração e só os produtos de que ele precisa ([boas práticas](https://docs.magalu.cloud/docs/account-management/turia/turia-iam/organization/additional-explanations/api-keys-good-practice), [criar uma chave](https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key)). A API key vale para o tenant inteiro e não tem permissão por recurso, então o filtro de grupo do plugin é a única barreira entre ela e as outras VMs da conta.

Escopos, o rótulo que o console da Magalu mostra para cada um ao criar a chave, e por que o plugin precisa deles:

| Escopo | Rótulo no console | Usado para |
|---|---|---|
| `virtual-machine.read` | "Permissão para leitura de virtual machines" | Listar e ler instâncias, tipos de máquina, imagens e logs de boot. |
| `virtual-machine.write` | "Permissão para criação de virtual machines" | Criar e apagar instâncias. |
| `network.read` | "Permissão para leitura de network" | Listar IPs públicos, para achar os que VMs apagadas deixaram para trás. |
| `network.write` | "Permissão para criação de network" | Apagar esses IPs públicos vazados. Sem os escopos de Network, a limpeza de IP vazado só registra um aviso e o endereço continua na conta. |
| `gdb:ssh-pkey-r` | "SSH Public Keys Read" | Conferir no `Init` se `ssh_key_name` existe. |

**Não está confirmado** se criar ou apagar uma VM com IP público exige `network.write`.

No `Init`, o plugin confere se `ssh_key_name` existe, usando a API global de chaves SSH. Essa checagem é de melhor esforço. Se a API responder 401 ou 403, por exemplo porque a chave não tem `gdb:ssh-pkey-r`, o plugin registra um aviso e segue. Uma chave não encontrada faz o `Init` falhar.

Use o valor que o console mostra como **API Key**. O par de chaves também tem um segredo: colar o segredo no lugar dá um 403 idêntico ao de um escopo faltando.

Exporte a chave no manager em vez de escrevê-la no `config.toml`:

```
export MGC_API_KEY=<api-key>
```

## Topologia recomendada

- Uma VM pequena e sempre ligada executa o runner manager e o plugin, dentro da mesma VPC dos workers.
- O plugin cria os workers nessa VPC e o runner se conecta a eles pelo **IP privado**.
- Um security group nos workers libera SSH **só a partir do manager** ([criar security groups](https://docs.magalu.cloud/docs/network/how-to/create-security-groups), [portas e security groups](https://docs.magalu.cloud/docs/network/additional-explanations/relation-ports-sg-vms)).
- Os workers chegam à internet por IPv4, com um IP público por VM ou por um NAT gateway.
- O plugin só consome IDs. Ele não cria VPC, sub-rede, security group, NAT gateway nem chave SSH. Declare essa infraestrutura de base com o [provider Terraform da Magalu](https://registry.terraform.io/providers/MagaluCloud/mgc/latest/docs).
- Prefira uma **imagem customizada pré-pronta** com Docker instalado (por exemplo construída com [Packer](https://docs.magalu.cloud/docs/computing/images/import-custom-images/automacao-com-packer-na-magalu-cloud)). Isso encurta o tempo até o primeiro job. Leia antes a ressalva sobre imagem customizada em [Limitações conhecidas](#limitações-conhecidas). Snapshot como origem ainda não é suportado (veja [Limitações conhecidas](#limitações-conhecidas)).

## Como as instâncias são gerenciadas

- Cada VM se chama `<name>-<8 hex>` e carrega a label `fleeting-group-<name>`. O plugin lista, conecta e apaga só VMs que tenham **as duas** marcas. Um grupo `ci` nunca captura VMs de um grupo `ci-arm`.
- O ID da instância é o UUID da VM, não o nome.
- Uma VM desligada, em erro ou suspensa é reportada como `running`, e o `Heartbeat` falha para ela. O runner então a substitui, e o plugin a apaga. Isso depende da feature flag acima.
- Uma VM que não fica pronta dentro de `creation_timeout`, ou que falha na criação, é apagada pelo plugin (veja os dois casos abaixo). O plugin nunca reporta o estado de timeout.
- **Depois de uma criação que falha, novas criações pausam por 1 minuto.** Uma criação que a API recusa, ou uma VM que o `Update` encontra num erro de criação, inicia a pausa, e cada nova falha a reinicia. Enquanto ela dura, o `Increase` não cria nada e devolve um erro com o tempo que falta; o runner pede de novo no ciclo seguinte. A pausa é fixa e não é configurável. Nos nossos testes, quando o tenant atingiu o limite de instâncias (10 VMs na nossa conta de teste), a Magalu aceitou a criação e a VM depois falhou de forma assíncrona:
  - às vezes com um status de quota: `creating_error_quota_instance`, slug `create_instance.quota.error`;
  - às vezes com um genérico: `creating_error`, slug `create_instance.error`. Vimos este quando várias criações foram enviadas em sequência.

  Nos dois casos, o plugin apaga a VM e pausa as criações por 1 minuto. Sem a pausa, ele criaria, falharia e apagaria uma VM a cada pedido do runner. O limite depende da conta, então mantenha o `max_instances` do runner abaixo da quota de instâncias da conta menos as VMs usadas em outros lugares.
- Um slug de quota ou de capacidade também interrompe o resto daquele `Increase`. Ele devolve quantas VMs foram aceitas.
- `Decrease` apaga só VMs que pertencem ao grupo, e uma VM que já não existe conta como sucesso.
- `Decrease` também libera o IPv4 público. Depois, o plugin confere de novo se o endereço sumiu. Se ele ainda existir, o plugin tenta apagá-lo de novo, mas só quando o endereço bate com o registrado, não está associado a nenhuma porta e foi criado até 10 minutos (antes ou depois) do horário de criação da VM. Caso contrário, deixa o endereço em paz: loga `public IP of deleted instance is now attached elsewhere, leaving it` em `info` quando o endereço está associado a uma porta, e `unattached public IP of deleted instance has no comparable created_at, leaving it` ou `unattached public IP with the address of a deleted instance was created at another time, leaving it` em `warn`. A lista de endereços pendentes fica em memória e se perde se o manager reiniciar.
- **Uma VM que o próprio plugin apagou** (erro de criação ou timeout de criação) é reportada como `deleting` até sumir. Se esse delete travar, por exemplo em `deleting_error`, o plugin reemite o delete no máximo uma vez a cada 60 segundos.
- **Uma VM que o runner pediu para apagar com `Decrease`** e que trava em `deleting_error` é reportada como `running`, e o `Heartbeat` dela falha. O runner repete o `Decrease` no ritmo dele. O intervalo de 60 segundos do plugin não vale para ela.
- O plugin nunca chama o `suspend` da Magalu.

## Notas de custo

- A Magalu cobra VM por segundo ([preços](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)) e, hoje, não cobra VM desligada. VM suspensa é cobrada ([termos de serviço, cláusula 1.1.8](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud)). O plugin nunca suspende, e apaga os workers em vez de desligá-los.
- IPv4 público, NAT gateway e tráfego de saída estão sem custo hoje, mas a Magalu avisa que pode começar a cobrar a qualquer momento ([preços de rede](https://docs.magalu.cloud/docs/network/prices)). O plugin pede à Magalu que libere o IP público de toda VM que apaga, e suporta workers sem IP público. Se um endereço ainda existir depois, o plugin só o apaga no caso restrito descrito em [Como as instâncias são gerenciadas](#como-as-instâncias-são-gerenciadas). Fora dele, deixa o endereço em paz de propósito e o registra no log. A lista de endereços pendentes se perde quando o manager reinicia, então confira a conta você mesmo depois de um restart.
- Cada `Update` loga, em nível `info`, a contagem e os IDs das VMs que carregam a label do grupo:
  `instance group inventory` com `count=<n> instances=<ids>`.
- Quando uma VM é apagada, o plugin confere depois que o IPv4 público dela sumiu (veja [Como as instâncias são gerenciadas](#como-as-instâncias-são-gerenciadas)). Vazamentos aparecem como linhas `warn`, como `deleted leaked public IP of a deleted instance` e `could not delete leaked public IP, will retry`.
- As linhas de log usam o formato `key=value` padrão do hclog, então um `grep` simples funciona. O log do plugin passa pelo log do runner:

```
# inventário: quantas VMs do grupo existem, e quais
journalctl -u gitlab-runner --no-pager | grep 'instance group inventory' | tail -n 1

# tudo que pode vazar custo: avisos de IP público e leituras ou deletes que falharam
journalctl -u gitlab-runner --no-pager | grep -E 'leaked public IP|public IP of deleted instance|unattached public IP|could not list public IPs to check the ones of deleted instances|could not read instance to delete|deleting instance failed'
```

`journalctl -u gitlab-runner` é a fonte de log padrão numa instalação por pacote com systemd. Se o seu runner escreve num arquivo, rode o mesmo `grep` nesse arquivo.

- Mantenha também uma checagem própria. Uma semana de uso não deve deixar VM nem IP órfão na conta.

## Limitações conhecidas

- **Sem snapshot como origem.** `snapshot_id` é rejeitado. Uma VM restaurada de um snapshot não herda as labels da VM de onde o snapshot veio, e o pedido de restauração não aceita labels, então a VM ficaria sem a marca que impede o plugin de mexer em outras VMs. Use `image`.
- **Imagem customizada não confirmada.** O `Init` aceita o nome de uma imagem customizada, mas ainda não está confirmado se a API resolve imagem customizada por `image.name` na criação (a testar na API real). Se a criação falhar com imagem customizada, use uma imagem pública e instale o Docker por `user_data_file`.
- **Sem Windows.** Os workers são Linux por SSH apenas. WinRM não é suportado.
- **Sem suspend nem resume.** O plugin não os suporta, e nunca usa o `suspend` da Magalu.
- **Uma região por configuração de runner.** Para usar as duas regiões, configure dois runners com valores de `name` diferentes.
- **A listagem de instâncias é filtrada no plugin.** A API só filtra por nome, e esse filtro é uma busca por substring sem distinguir maiúsculas, então o plugin lista o tenant inteiro e filtra pelo padrão exato de nome e pela label. Tenants grandes custam mais chamadas à API. A listagem precisa estar completa: um resultado parcial é erro, não uma lista menor.
- **Riscos residuais aceitos.**
  - Se uma única VM tiver `created_at` ou `updated_at` malformado, a listagem inteira falha, e o `Update` do grupo também, até o dado ser corrigido. Isso vem do SDK Go da Magalu. Nenhum dado assim foi observado.
  - Num tenant com mais de 1000 VMs, uma VM apagada e outra criada entre duas páginas da listagem podem passar despercebidas. A API não tem cursor para evitar isso.
  - Se uma mensagem de erro de criação ecoar menos de 10 bytes seguidos do seu `user_data`, o trecho não é redigido. Erros de criação nunca carregam o corpo cru da resposta, só o status, o `slug` e uma mensagem limpa.
- **Uma VM que falha e some antes do primeiro `Update`** não pode ser observada pelo plugin.
- A Magalu não publica limite de taxa da API. Uma medição não recebeu nenhum 429 até cerca de 157 requisições por segundo durante 30 segundos, e a API não enviou headers de limite de taxa. Mesmo assim, o plugin limita as próprias leituras a 5 requisições por segundo, com rajada de 10.

## Troubleshooting

Os logs do plugin passam pelo log do runner. Use o nome do grupo para filtrá-los. As mensagens do plugin estão em inglês.

| Sintoma | O que significa e o que fazer |
|---|---|
| `invalid plugin_config: ...` na inicialização | Uma ou mais chaves são inválidas. Todos os problemas vêm juntos. Corrija todos e reinicie. |
| `snapshot_id is not supported in this version, use image` | Remova `snapshot_id` e defina `image`. |
| `name "..." must match ...` | Use letras minúsculas, dígitos e hífens, de 1 a 48 caracteres, começando e terminando com letra ou dígito. |
| `labels[N] "..." must have only lowercase letters, digits and hyphens, and start and end with a letter or digit` | A API da Magalu recusaria toda VM com essa label. Escreva-a com letras minúsculas, dígitos e hífens, por exemplo `env-prod` em vez de `env=prod`. |
| `validating api_key: ... status 403` | Falta à chave o escopo `virtual-machine.read`, ou o valor não é a API key: o segredo do par de chaves dá o mesmo 403. Copie o valor mostrado como **API Key**. |
| `api_key is required: set it in plugin_config or in MGC_API_KEY` | Defina a variável de ambiente no manager, ou a chave da configuração. |
| `connector_config username is required` | Defina `username` em `[runners.autoscaler.connector_config]`. |
| `connector_config protocol "..." is not supported, only "ssh"` | Use `protocol = "ssh"` ou deixe vazio. |
| `machine_type "..." not found in region ...` ou `image "..." not found in region ...` | Confira o nome e a `region`. |
| `ssh_key_name "..." not found in the account` | Cadastre a chave no console da Magalu antes. |
| aviso `could not verify ssh_key_name, the API key lacks access to the SSH key API; continuing` | A checagem da chave recebeu 401 ou 403 e foi pulada. O grupo sobe mesmo assim. Veja [API key](#api-key). |
| aviso `a creation failed, pausing new creations; the tenant quota may be exhausted`, e depois o `Increase` devolve `creations are paused for ... after a creation failure` | Uma criação falhou, ou uma VM falhou depois de aceita. O aviso traz a VM, seu status e `error_slug`, ou o status HTTP e o slug. Nos nossos testes, um tenant no limite de instâncias apareceu assim: a criação foi aceita, e a VM depois falhou em `creating_error_quota_instance` com `error_slug=create_instance.quota.error`, ou, quando várias criações foram enviadas em sequência, em `creating_error` com `error_slug=create_instance.error`. O plugin apagou a VM que falhou e não cria nada por 1 minuto. Se repetir, confira no console a quota de instâncias da conta, libere VMs ou mantenha o `max_instances` abaixo da quota menos as VMs usadas em outros lugares. |
| `creating instance failed` com `slug=create_error_quota_vcpu` (ou outro slug de quota ou capacidade), seguido de `quota or capacity exhausted, stopping the remaining creations` | A Magalu recusou criar uma VM. O log traz o `slug` da API. Aumente a quota, escolha outro tipo de máquina ou zona, ou reduza `max_size`. Veja [quota](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/quota) e [capacidade](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity). O plugin interrompe o resto daquele `Increase`, e `increase done` mostra `requested` contra `created`. Novas criações então pausam por 1 minuto, e o runner tenta de novo depois disso. Uma VM que falha depois de aceita loga `instance creation failed, deleting it` com `error_slug` e `error_message`. |
| `instance did not become ready within creation_timeout, deleting it` | Depois de `creation_timeout`, o plugin loga esta linha com `init_logs`, as últimas linhas (no máximo 50) do log de boot da VM, e então a apaga. Linhas que pareçam a sua API key ou o `user_data` aparecem como `[REDACTED]`. Veja a saída do cloud-init para achar a causa ([documentação do log de boot](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs)). Enquanto apaga a VM, o plugin a reporta como `deleting`, nunca `timeout`. Se o log de boot não puder ser lido, `could not read the boot log of a timed out instance` é logado antes. |
| aviso `instance has no created_at, creation_timeout cannot apply` | A VM é mantida como em criação e não é apagada, porque o plugin precisa de evidência positiva antes de apagar. Isso não deveria ocorrer com a API real. Reporte se ocorrer. |
| aviso `instance has an unknown state or status literal, reporting it running` | A API devolveu um `state` ou `status` que o plugin não conhece (os dois estão na linha). A VM é tratada como `running` e o `Heartbeat` falha para ela. Reporte o valor. |
| aviso `heartbeat could not read the instance, reporting it healthy` | Erro transitório da API ou de rede. Nenhuma ação é necessária. Se repetir para todas as VMs, confira a API key e a conectividade do manager. |
| aviso `deleted leaked public IP of a deleted instance`, ou `could not delete leaked public IP, will retry` | O `Decrease` removeu a VM mas o IP público dela ainda existia. A primeira linha significa que o plugin limpou. A segunda, que ele tentará de novo no próximo `Update`. Se continuar falhando, libere o endereço no console. Endereços associados a uma porta, ou criados em outro momento que a VM, ficam em paz de propósito (veja as linhas em [Como as instâncias são gerenciadas](#como-as-instâncias-são-gerenciadas)). A lista de pendências fica em memória, então reiniciar o manager a esquece. |
| aviso `refusing to delete an instance outside the group` | O runner pediu para apagar uma VM sem o padrão de nome ou a label do grupo. O plugin não mexeu nela. É o filtro de grupo funcionando. |
| Workers nunca recebem jobs, ou jobs vão para uma VM desligada | Confira se `FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` está em `[runners.feature_flags]`. |
| Menos workers que o esperado | Confira os dois tetos: vale o menor entre `max_size` e `max_instances`. |
| Instâncias somem quando o runner reinicia | Sem `state_storage` (Beta), o runner remove as instâncias existentes ao subir. |

## Contribuindo

Veja [CONTRIBUTING.md](CONTRIBUTING.md).

## Licença

MIT. Veja [LICENSE](LICENSE) e [NOTICE](NOTICE). O código parte do [plugin fleeting da DigitalOcean](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean), também MIT, e mantém o aviso de copyright dele. A biblioteca [mgc-sdk-go](https://github.com/MagaluCloud/mgc-sdk-go) é [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0) e os termos de atribuição dela valem para as distribuições binárias.
