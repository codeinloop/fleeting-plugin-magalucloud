# Discovery C — lado GitLab/fleeting (insumo para M1)

Data de consulta de todos os itens: 2026-10-24.
Fontes locais (clones somente leitura) em `scratchpad/src/`; os commits lidos foram:

| Repo | URL de origem | Commit HEAD | Data do commit |
|---|---|---|---|
| fleeting | https://gitlab.com/gitlab-org/fleeting/fleeting | `aac25dbcef04` | 2026-10-22 |
| fleeting-artifact | https://gitlab.com/gitlab-org/fleeting/fleeting-artifact | `eacd6bf42717` | 2026-10-22 |
| fleeting-plugin-digitalocean | https://gitlab.com/alexqrid/fleeting-plugin-digitalocean | `537f9fd106d2` | 2026-08-16 |
| fleeting-plugin-hetzner | https://gitlab.com/hetznercloud/fleeting-plugin-hetzner | `17e06d068ce1` (tag v1.4.7) | 2026-10-22 |

Documentação e código do runner: arquivos raw de `https://gitlab.com/gitlab-org/gitlab-runner/-/raw/<ref>/...`
(`main` para docs e CHANGELOG; tags `vX.Y.Z` para `common/config.go` e `helpers/featureflags/flags.go`),
mais a API pública `https://gitlab.com/api/v4/projects/gitlab-org%2Fgitlab-runner/merge_requests/<n>`.
Notação `arquivo:linha` abaixo é relativa à raiz de cada repo.

---

## Parte 1 — Verificação das afirmações da spec

VER-C1 — Conjunto de métodos de `provider.InstanceGroup` (REQ-001, 4.1)
Resposta: CONFIRMED — a interface tem exatamente os 9 métodos citados: `Init`, `Update`, `Increase`, `Decrease`, `ConnectInfo`, `Heartbeat`, `Suspend`, `Resume`, `Shutdown`.
Evidência: fleeting `provider/interface.go:12-67` · assinaturas exatas:
```go
Init(ctx context.Context, logger hclog.Logger, settings Settings) (ProviderInfo, error)
Update(ctx context.Context, fn func(instance string, state State)) error
Increase(ctx context.Context, n int) (succeeded int, err error)
Decrease(ctx context.Context, instances []string) (succeeded []string, err error)
ConnectInfo(ctx context.Context, instance string) (ConnectInfo, error)
Heartbeat(ctx context.Context, instance string) error
Suspend(ctx context.Context, instances []string) (succeeded []string, err error)
Resume(ctx context.Context, instances []string) (succeeded []string, err error)
Shutdown(ctx context.Context) error
```
`hclog` = `github.com/hashicorp/go-hclog` (`interface.go:9`) · 2026-10-24
Inferência (se houver): nenhuma.
Impacto na spec: nenhum.

VER-C2 — Campos e tipos de `ProviderInfo` (REQ-002)
Resposta: CONFIRMED com ressalva importante — os campos são `ID string`, `MaxSize int`, `Version string`, `BuildInfo string`, `Capabilities []Capability`; porém, quando o plugin é servido via `plugin.Main` (ou `plugin.Serve` + `plugin.WithVersion`), a biblioteca SOBRESCREVE `Version`/`BuildInfo` com o `VersionInfo` passado ao `Main`.
Evidência:
- fleeting `provider/interface.go:91-103` · `type ProviderInfo struct { ID string; MaxSize int; // Version and BuildInfo describe the plugin binary. When the plugin is served with a version (plugin.Main, or plugin.Serve with plugin.WithVersion) the library reports that version instead and these are ignored. Version string; BuildInfo string; Capabilities []Capability }` · 2026-10-24
- fleeting `internal/plugin/instance_group_server.go:51-59` · "The version served with the plugin wins over the one Init reports ... `if s.Version != "" { info.Version = s.Version; info.BuildInfo = s.BuildInfo }`" · 2026-10-24
- fleeting `internal/plugin/instance_group_server.go:68` · `MaxSize: uint32(info.MaxSize)` (vai pelo fio como uint32) · 2026-10-24
- `Capability` é `type Capability string` com uma única constante `CapabilitySuspendResume Capability = "suspend_resume"` (`interface.go:84-88`).
- DO devolve `Capabilities: nil` (`provider.go:129`); Hetzner devolve `[]provider.Capability{}` (`provider.go:160`).
Inferência (se houver): "Capabilities vazio" pode ser `nil` ou slice vazio; ambos viram lista vazia no gRPC (`instance_group_server.go:61-64` itera com `make(..., len(...))`). Preencher `Version`/`BuildInfo` em `Init` é redundante se `cmd/` usar `plugin.Main(impl, Version)`, como DO e Hetzner fazem — mas é inofensivo e ambos preenchem.
Impacto na spec: REQ-002 (registrar que `Version`/`BuildInfo` efetivos vêm do `VersionInfo` passado a `plugin.Main`; preenchimento em `Init` é secundário). Observação lateral: o DO usa `MaxSize` fixo `100` (`provider.go:33`) e o Hetzner `math.MaxInt` (`provider.go:157`); a spec (4.3) usa `max_size` configurável, o que é uma escolha própria, não herdada do scaffold.

VER-C3 — Constantes de `State` (4.2)
Resposta: CONFIRMED — existem 8 constantes string: `StateCreating="creating"`, `StateRunning="running"`, `StateDeleting="deleting"`, `StateDeleted="deleted"`, `StateTimeout="timeout"`, `StateSuspending="suspending"`, `StateSuspended="suspended"`, `StateResuming="resuming"`.
Evidência: fleeting `provider/interface.go:70-81` · `type State string; const ( StateCreating State = "creating" ... StateResuming State = "resuming" )` · 2026-10-24
Também: `internal/plugin/instance_group_server.go:76-80` · estado não reconhecido pelo enum proto é descartado com log `"skipping instance with unknown state"` · 2026-10-24
Inferência (se houver): nenhuma.
Impacto na spec: nenhum.

VER-C4 — Erros nomeados `ErrSuspendResumeNotSupported` e `ErrInstanceUnhealthy` (REQ-001, REQ-008)
Resposta: CONFIRMED — ambos existem no pacote `provider` (`gitlab.com/gitlab-org/fleeting/fleeting/provider`), com esses nomes exatos; há também `ErrCapabilityNotSupported`, que `ErrSuspendResumeNotSupported` embrulha.
Evidência: fleeting `provider/interface.go:165-169` · `ErrInstanceUnhealthy = errors.New("instance is unhealthy")`, `ErrCapabilityNotSupported = errors.New("capability not supported")`, `ErrSuspendResumeNotSupported = fmt.Errorf("%w: %s", ErrCapabilityNotSupported, CapabilitySuspendResume)` · 2026-10-24
Uso de referência: DO `provider.go:400,406` (`fmt.Errorf("%w: droplet %s no longer exists", provider.ErrInstanceUnhealthy, instanceID)`), DO `provider.go:414-421` e Hetzner `provider.go:317-323` (`return nil, provider.ErrSuspendResumeNotSupported`).
Inferência (se houver): nenhuma.
Impacto na spec: nenhum.

VER-C5 — Campos de `ConnectInfo` (REQ-007)
Resposta: CONFIRMED, com mais campos do que a spec menciona — `ConnectInfo` embute `ConnectorConfig` e acrescenta `ID`, `ExternalAddr`, `InternalAddr`, `Expires *time.Time`; `ConnectorConfig` tem `OS`, `Arch`, `Protocol`, `ProtocolPort int`, `Username`, `Password`, `Key []byte`, `UseStaticCredentials bool`, `Keepalive`, `Timeout time.Duration`.
Evidência: fleeting `provider/interface.go:109-123` e `:153-163` · `type ConnectInfo struct { ConnectorConfig; ID string; ExternalAddr string; InternalAddr string; Expires *time.Time }` · 2026-10-24. Constantes: `ProtocolSSH="ssh"`, `ProtocolWinRM="winrm"`, `ProtocolWinRMHttps="winrm+https"`, `DefaultProtocolPorts` (ssh:22) (`interface.go:141-151`).
Padrão DO: copia `g.settings.ConnectorConfig` e preenche defaults `Username="root"`, `Arch="amd64"`, `OS="linux"`, `Protocol=ssh`, `ProtocolPort=22` só quando vazios (`provider.go:355-390`).
Inferência (se houver): o runner lê `key_path` e entrega o conteúdo em `Settings.Key` (a fleeting nunca vê o caminho) — ver `instance_group_server.go:33-46`, que só repassa `Key []byte`. Isso não muda REQ-013, só esclarece que o plugin recebe bytes.
Impacto na spec: REQ-007 (considerar preencher `OS`, `Arch`, `Protocol`, `ProtocolPort` como o DO faz; `Arch` importa porque a Magalu pode ter tipos arm64 — QST nova, se aplicável).

VER-C6 — Assinatura do callback de `Update` (CON-006)
Resposta: CONFIRMED — `fn func(instance string, state State)`, sem estado anterior nem retorno.
Evidência: fleeting `provider/interface.go:17` · `Update(ctx context.Context, fn func(instance string, state State)) error` · 2026-10-24
Inferência (se houver): nenhuma.
Impacto na spec: nenhum.

VER-C7 — Diretiva `go` da fleeting (CMP-001)
Resposta: CONFIRMED — `go.mod` da fleeting declara `go 1.26.0` e NÃO tem diretiva `toolchain`.
Evidência: fleeting `go.mod:3` · `go 1.26.0` (arquivo inteiro lido; não há linha `toolchain`) · 2026-10-24. A CI da própria fleeting testa com `golang:1.26` (`.gitlab-ci.yml:19-23`, `GO_VERSION: ["1.26"]`).
Contraponto (fontes divergem no ecossistema): Hetzner `go.mod:3-5` · `go 1.26.10` / `toolchain go1.27.3`; DO `go.mod:3` · `go 1.26.0`; fleeting-artifact `go.mod:3` · `go 1.26.0`.
Inferência (se houver): existe Go 1.27 publicado (o Hetzner já usa toolchain 1.27.3), então "1.26.0" é um piso, não a versão mais nova. Uma imagem `golang:1.26` no CI satisfaz `go 1.26.0`.
Impacto na spec: nenhum (CMP-001 confere). Sugestão ao Lead: registrar em 7.2 se a imagem de CI será `golang:1.26` (flutuante no patch) ou fixa em patch.

VER-C8 — Versão da biblioteca fleeting utilizável como dependência
Resposta: A fleeting NÃO tem tags; a versão utilizável é a pseudo-versão `v0.0.0-20261022072814-aac25dbcef04` (HEAD de `main`, 2026-10-22).
Evidência:
- `git ls-remote --tags https://gitlab.com/gitlab-org/fleeting/fleeting.git` → sem nenhuma tag (só branches) · 2026-10-24
- `https://proxy.golang.org/gitlab.com/gitlab-org/fleeting/fleeting/@v/list` → vazio; `.../@latest` → `{"Version":"v0.0.0-20261022072814-aac25dbcef04","Time":"2026-10-22T07:28:14Z", ... "Hash":"aac25dbcef04f42258dca71fee0e7498c44f4f26"}` · 2026-10-24
- Precedentes: DO fixa `v0.0.0-20260813222725-8ff22c91c4de` (`go.mod:9`); Hetzner fixa `v0.0.0-20261007103110-1a9ff2408b83` (`go.mod:11`).
Inferência (se houver): "fixar a versão da biblioteca" (CMP-001) significa fixar uma pseudo-versão; não há SemVer da fleeting a seguir. A interface lida (VER-C1..C6) é a do commit `aac25dbcef04`.
Impacto na spec: CMP-001, PLT-001 (trocar "versão da biblioteca" por "pseudo-versão `v0.0.0-20261022072814-aac25dbcef04` ou a que o Lead escolher, registrada em 7.2").

VER-C9 — Precedentes do DO citados pela spec (REQ-001, REQ-015, D-007, 4.3)
Resposta: CONFIRMED nos quatro pontos, mais uma DIFERENÇA relevante para REQ-011: o `Shutdown` do DO apaga todas as droplets.
Evidência:
- REQ-015: DO `provider.go:208` · `update(strconv.Itoa(droplet.ID), state)` (ID numérico) · 2026-10-24
- D-007(b): DO `provider.go:199-206` · `case doclient.StatusOff, doclient.StatusArchive: ... state = provider.StateDeleting`; default também `StateDeleting` · 2026-10-24
- 4.3 `creation_timeout`: DO `provider.go:26` · `defaultCreationWaitTimeout = 5 * time.Minute`, chave JSON `creation_wait_timeout` (`provider.go:55`) · 2026-10-24
- REQ-001: DO `provider.go:414-421` · Suspend/Resume → `ErrSuspendResumeNotSupported` · 2026-10-24
- DIFERE de REQ-011: DO `provider.go:423-451` · "Shutdown as digitalocean charges for the shutdown instances let's make shutdown equivalent to delete" — lista por tag e chama `DeleteDroplets`. O Hetzner `provider.go:303-315` só apaga a chave SSH que ele mesmo criou.
Inferência (se houver): ao copiar o scaffold do DO, o `Shutdown` precisa ser reescrito (padrão Hetzner) para atender REQ-011.
Impacto na spec: nenhum na spec; alerta para o plano de M1 (item de scaffold não pode herdar `Shutdown` do DO).

VER-C10 — Limiter do Hetzner como referência (REL-003, D-009, PAT-002)
Resposta: DIFFERS — o "limiter" do Hetzner não é um rate limiter (token bucket) nem usa `golang.org/x/time/rate`; é um backoff por contagem de falhas, por operação, aplicado só a `Increase` e `Decrease` (escritas), nunca a `Update`/`Heartbeat`/`ConnectInfo`.
Evidência:
- Hetzner `internal/limiter/limiter.go:13-20,54-69,103-112` · `type Limiter struct { backoffAfter int; backoffFunc hcloud.BackoffFunc; counterMap map[string]int; ... }`; `backoff`: `if l.counterMap[id] < l.backoffAfter { return 0 }` ... `return l.backoffFunc(max(l.counterMap[id]-l.backoffAfter, 0))`; `Limit`: `logger.Warn("too many failures, limiting request rate", ...)` e dorme respeitando `ctx` · 2026-10-24
- Hetzner `provider.go:146-153` · `limiter.New(limiter.Opts{ BackoffAfter: 10, BackoffFunc: hcloud.ExponentialBackoffWithOpts(... Base: time.Second, Multiplier: 2, Cap: 60 * time.Second) })` · 2026-10-24
- Hetzner `provider.go:208-220` e `:236-248` · `op := g.limiter.Operation("increase")` / `("decrease")`; contador sobe quando o erro é `ResourceUnavailable`, `ResourceLimitExceeded` ou `NotFound` · 2026-10-24
- `Update` (`provider.go:164-205`), `ConnectInfo` (`:259-296`) e `Heartbeat` (`:298-301`, no-op) não passam pelo limiter.
- `grep` por `x/time` / `rate.NewLimiter` no repo Hetzner: nenhuma ocorrência. Dependência do pacote: só `hcloud-go` (`BackoffFunc`) e `go-hclog`.
- Ponto relacionado: o DO limita concorrência de criação com semáforo `maxConcurrentCreates = 10` (`provider.go:28-30,236`) e usa retry do godo (`internal/doclient/doclient.go:67-74`, `retryMax = 4`, espera 1–30 s).
Inferência (se houver): REL-003/D-009 pedem um limiter de LEITURAS "com referência no Hetzner", mas o Hetzner não tem isso. Para leituras, a opção natural seria `golang.org/x/time/rate` (já aparece como dependência indireta do DO, `go.mod` `golang.org/x/time v0.15.0 // indirect`), mas é escolha nova, não precedente.
Impacto na spec: REL-003, D-009, PAT-002 (reescrever "referência de implementação: o limiter do Hetzner" — ou ele vira referência de backoff por falha em escrita, ou o limiter de leitura passa a ser decisão própria, registrada em 7.2).

VER-C11 — "`Heartbeat` reprova e o runner substitui após `failure_threshold`" (REQ-008) — ver também QST-008
Resposta: CONFIRMED pela documentação; a FF tem padrão `false`.
Evidência: runner `docs/configuration/feature-flags.md:85` · "| `FF_USE_FLEETING_ACQUIRE_HEARTBEATS` | `false` | No | | When enabled, fleeting instance connectivity is checked before a job is assigned to an instance. |"; `docs/configuration/advanced-configuration.md:1633` · "`failure_threshold` | The maximum number of consecutive health failures before the fleeting plugin replaces an instance. See also the heartbeat feature. Default: `3`." · 2026-10-24
Inferência (se houver): nenhuma.
Impacto na spec: nenhum.

---

## Parte 2 — QST-008

QST-008
Resposta: A versão mínima que suporta todos os recursos que a spec usa é **GitLab Runner 18.3.0** pelo código-fonte (18.4 pela documentação, que diverge); recurso por recurso: OCI/`fleeting install` 16.11, `scale_throttle` 17.0.0, `state_storage` 17.5.0, `FF_USE_FLEETING_ACQUIRE_HEARTBEATS` 17.9.0 (MR com milestone 17.10), `failure_threshold` 18.3.0 (docs dizem 18.4).
Evidência:
- **OCI / `gitlab-runner fleeting install`**: `docs/fleet_scaling/fleeting.md:54-58` · "[Introduced](.../merge_requests/4690) OCI registry distribution in GitLab Runner 16.11" · 2026-10-24. O DO declara o mesmo piso nas release notes: DO `ci/release-notes.sh:24` · "Requires GitLab Runner 16.11 or later."
- **`[runners.autoscaler.scale_throttle]`**: `advanced-configuration.md:1652-1658` · "Introduced in GitLab Runner v17.0.0." · CHANGELOG `## v17.0.0 (2024-05-16)` · "Add support for taskscaler scale throttle !4722" (linha 2692) · MR !4722 milestone `17.0`, merged 2024-04-22 (API) · código: `common/config.go` em `v16.11.0` sem `scale_throttle`; em `v17.0.0` linha 285 · `ScaleThrottle AutoscalerScaleThrottle \`toml:"scale_throttle,omitempty"\`` · 2026-10-24. Concordam.
- **`[runners.autoscaler.state_storage]`**: `advanced-configuration.md:1707-1719` · "Status: Beta" · "Introduced in GitLab Runner 17.5.0." · código: `v17.4.0` sem `state_storage`; `v17.5.0` `common/config.go:293` · `StateStorage AutoscalerStateStorage \`toml:"state_storage,omitempty"\`` · CHANGELOG `## v17.6.0 (2024-11-20)` · "Add taskscaler state storage options [!5061]" (MR !5061 milestone `17.6`) · 2026-10-24. A seção existe desde 17.5.0; o MR de 17.6 acrescentou opções. Recurso ainda Beta.
- **`FF_USE_FLEETING_ACQUIRE_HEARTBEATS`**: a tabela de feature flags não tem coluna de versão (`feature-flags.md:46-47`). CHANGELOG lista o mesmo item em DUAS versões: `## v17.9.0 (2025-02-20)` (linha 1867) e `## v17.10.0 (2025-03-19)` (linha 1773) · "Add support for fleeting heartbeats/connectivity check before instance acquisition [!5340]" · MR !5340: milestone `17.10`, merged `2025-02-20T00:32:27Z` (API) · código: `helpers/featureflags/flags.go` em `v17.8.0` sem a flag; em `v17.9.0` linha 50 · `UseFleetingAcquireHeartbeats string = "FF_USE_FLEETING_ACQUIRE_HEARTBEATS"` e linhas 398-401 (`DefaultValue: false`) · 2026-10-24. Fontes divergem (milestone 17.10 vs. código na tag 17.9.0); o código da tag é o mais forte: presente em 17.9.0.
- **`failure_threshold`**: `advanced-configuration.md:1633` · "Introduced in [GitLab Runner 18.4](.../merge_requests/5777)" · mas CHANGELOG `## v18.3.0 (2025-08-21)` (linha 1414) · "Allow customization of taskscaler and fleeting parameters in config.toml [!5777]" · MR !5777 milestone `18.3`, merged 2025-08-15 · código: `v18.2.0` sem o campo; `v18.3.0` `common/config.go:296` · `FailureThreshold int \`toml:"failure_threshold,omitempty"\`` · 2026-10-24. Fontes divergem: docs 18.4, código/CHANGELOG/milestone 18.3.0.
- Também do MR !5777 (docs dizem 18.4): `deletion_retry_interval`, `shutdown_deletion_interval`, `shutdown_deletion_retries` (`advanced-configuration.md:1630-1632`). A spec não usa essas chaves.
- Contexto: versão mais recente do runner no CHANGELOG é `## v19.5.1 (2026-10-22)` (linha 1).
Inferência (se houver): (1) Antes de 18.3 o runner rejeitaria/ignoraria `failure_threshold` no TOML; se o README quiser ser conservador, declare "18.4 ou superior" (o que a doc oficial afirma) e mencione que 18.3 já tem o campo. (2) Não foi verificado se o comportamento de substituição por heartbeat existia antes de 18.3 com limiar fixo (o CHANGELOG de v18.0.0, linha 1664, cita "Upgrade taskscaler dependency with updated heartbeat functionality [!5553]") — só que o campo configurável aparece em 18.3. (3) Nenhuma fonte trata "versão mínima testada"; o mantenedor só vai testar a versão que rodar no M3.
Impacto na spec: CMP-004, DOC-001, 4.4, REQ-008 (declarar versão mínima no README: 18.3.0 pelo código / 18.4 pela doc — decisão do Lead em 7.2); seção 9 (`state_storage` é Beta).

---

## Parte 3 — Fatos para o scaffold (M1)

FACT-C1 — `main` do plugin e injeção de versão
Resposta: `cmd/<nome>/main.go` só chama `plugin.Main(&pkg.InstanceGroup{}, pkg.Version)`; a versão é um `plugin.VersionInfo` no pacote raiz, com campos preenchidos por `-ldflags -X`.
Evidência:
- DO `cmd/fleeting-plugin-digitalocean/main.go:1-11` · `plugin.Main(&digitalocean.InstanceGroup{}, digitalocean.Version)` · 2026-10-24
- DO `version.go:9-75` · `const NAME = "fleeting-plugin-digitalocean"`; `var ( BUILT string; REFERENCE string )` ("set at link time by the build task"); `Version = versionInfo()` deriva `Version` de `debug.ReadBuildInfo().Main.Version` (tag `vX.Y.Z` quando o checkout está limpo, senão pseudo-versão) e `Revision` de `vcs.revision` (+`+dirty` quando `vcs.modified`) · 2026-10-24
- DO `Taskfile.yml:76,80` · `GO_LDFLAGS: -s -w -X {{.PKG}}.BUILT={{.BUILT}} -X {{.PKG}}.REFERENCE={{.REFERENCE}}`; `go build -trimpath -ldflags "{{.GO_LDFLAGS}}" -o {{.OUTPUT}} ./cmd/{{.NAME}}` · 2026-10-24
- Hetzner (alternativa mais simples): `version.go:7-25` · `var ( NAME = "fleeting-plugin-hetzner"; VERSION = "dev"; REVISION = "HEAD"; REFERENCE = "HEAD"; BUILT = "now" )`; `Makefile:20-23` · `-X $(PKG).NAME=... -X $(PKG).VERSION=$(VERSION) -X $(PKG).REVISION=... -X $(PKG).BUILT=... -X $(PKG).REFERENCE=... -w -extldflags '-static'` · 2026-10-24
- fleeting `plugin/plugin.go:101-164` · `Main` aceita subcomandos `version` (ou `-version`), `bootstrap <repo>` e `serve`/default; preenche `Version`/`Revision`/`BuiltAt` a partir do build info quando vazios · 2026-10-24
Inferência (se houver): o estilo DO (versão derivada da tag pelo toolchain) evita esquecer de atualizar uma variável `VERSION`; o estilo Hetzner exige que o Makefile carregue a versão.
Impacto na spec: nenhum (atende REQ-002 junto com VER-C2).

FACT-C2 — Decodificação de `plugin_config`
Resposta: A fleeting faz `json.Unmarshal(req.Config, s.Impl)` direto na struct do `InstanceGroup`; a configuração é declarada como campos exportados com tag `json:"..."` na própria struct.
Evidência: fleeting `internal/plugin/instance_group_server.go:29` · `if err := json.Unmarshal(req.Config, s.Impl); err != nil { return nil, fmt.Errorf("unmarshaling config: %w", err) }`; `plugin/plugin.go:37-39` · "Serve automatically initializes the provided InstanceGroup with JSON data ... based on `json:` tags"; DO `provider.go:47-56` (campos `json:"access_token"`, `json:"name"`, `json:"creation_wait_timeout"` ...); validação com `errors.Join` em `provider.go:133-156` · 2026-10-24
Inferência (se houver): durações chegam como string (DO faz `time.ParseDuration` em `Init`, `provider.go:86-96`); listas TOML viram arrays JSON (Hetzner aceita string ou lista com `LaxStringList`, `config_types.go`).
Impacto na spec: 4.3 (nomes de chave em snake_case como tag JSON).

FACT-C3 — Layout do plugin DigitalOcean (base PAT-001)
Resposta: Pacote raiz `digitalocean` com provider + conector + versão; cliente em `internal/doclient` atrás da interface `API`; fake em `internal/doclient/fake`; sem Makefile e sem `.golangci.yml` (usa Taskfile).
Evidência (árvore completa, commit 537f9fd):
- `cmd/fleeting-plugin-digitalocean/main.go` → `main` (FACT-C1).
- `provider.go` (466 linhas) → `InstanceGroup` + 9 métodos; `var _ provider.InstanceGroup = (*InstanceGroup)(nil)` (`:21`); cliente injetável: `client doclient.API` (`:66`) e `if g.client == nil { client, err := doclient.New(...) }` (`:106-112`).
- `connector_ssh.go` (94 linhas) → gera RSA 4096 ou lê a chave de `settings.Key`, registra a pública na conta (`CreateOrGetSSHKey`), salva PEM em `ssh_private_key_file` (`:27-94`); pulado quando `use_static_credentials` (`provider.go:160-166`).
- `version.go` → FACT-C1.
- `internal/doclient/doclient.go` (326) → `type API interface { ListDroplets; GetDroplet; CreateDroplet(ctx, req, timeout) (cria e espera ativo; apaga se estourar); DeleteDroplets (parcial); CreateOrGetSSHKey; DeleteSSHKey }` (`:26-53`); `ErrDropletNotFound` (`:24`); retry do godo (`:67-74`); `pollInterval` só sobrescrito em teste (`:62-64`).
- `internal/doclient/status.go` → constantes de status `new/active/off/archive` com link da API (`:3-11`).
- `internal/doclient/fake/fake.go` (265) → FACT-C4.
- `internal/doclient/doclient_test.go` (512), `provider_test.go` (709), `provider_integration_test.go` (104) → FACT-C8.
- `.gitlab-ci.yml`, `Taskfile.yml`, `ci/*.sh` → FACT-C5/C6.
- Outros: `config.toml` (exemplo do runner), `docker-compose.yml`, `README.md`, `CHANGELOG.md`, `AGENTS.md`, `.gitignore` (`out/*`, `tmp/*`), `LICENSE`.
Inferência (se houver): não há `.golangci.yml` no DO; o lint roda com defaults do golangci-lint v2. Para a config de lint, as referências disponíveis são a da fleeting (FACT-C9) e a do Hetzner.
Impacto na spec: PAT-001 (o scaffold DO usa Taskfile, não Makefile; a spec/0.2 fala em "Makefile" — Lead decide qual).

FACT-C4 — Estrutura do fake do DO
Resposta: Struct `fake.API` em memória, zero value usável, com mapa de recursos, registro de chamadas e um campo `XxxFunc` por método para sobrescrever comportamento (injeção de falha).
Evidência: DO `internal/doclient/fake/fake.go:15` · `var _ doclient.API = (*API)(nil)`; `:17-21` · `type Call struct { Method string; Args []any }`; `:28-53` · `Droplets map[int]*godo.Droplet`, `Keys map[string]int`, `CreatedStatus string` (padrão active), `calls []Call`, `nextID int`, e `ListDropletsFunc`, `GetDropletFunc`, `CreateDropletFunc`, `DeleteDropletsFunc`, `CreateOrGetSSHKeyFunc`, `DeleteSSHKeyFunc`; `:57-63` · `New(tag string, statuses ...string) *API` (IDs 1..n); `:66-95` · `AddDroplet` com IPs de documentação `192.0.2.x` / `10.0.0.x`; `:98-117` · `Calls()`, `CallCount(method)`; `sync.Mutex` em tudo · 2026-10-24
Testes injetam o fake pelo campo não exportado: DO `provider_test.go:50-65` · `newGroup(t, client doclient.API, settings)` monta `&InstanceGroup{ ..., client: client }`; chaves de teste ed25519 geradas na hora (`:31-47`).
Inferência (se houver): o padrão casa com SEC-007 (IPs de documentação RFC 5737, nenhuma credencial real em fixture).
Impacto na spec: seção 6 (padrão do fake confirmado).

FACT-C5 — `.gitlab-ci.yml` do DO
Resposta: Estágios `build/upload/release`; lint só em MR; testes em MR/default/tag; build multi-arch, upload, OCI e release só em tags; tudo via `task`.
Evidência: DO `.gitlab-ci.yml` · `default: tags: [gitlab-org]` (`:1-3`); `GOLANG_IMAGE: golang:1.26`, `GOLANG_ALPINE_IMAGE: golang:1.26-alpine`, `TASK_VERSION: v3.52.0`, `CGO_ENABLED: 0` (`:5-11`); task instalado com `wget -qO- https://taskfile.dev/install.sh | sh` (`:15-18`); `linter`: `image: registry.hub.docker.com/golangci/golangci-lint:v2.12.2-alpine`, `rules: if $CI_MERGE_REQUEST_ID`, `golangci-lint run ./...` (`:41-47`); `tests`: `task test` = `CGO_ENABLED=1 go test -race -count=1 ./...` (`:49-57`, `Taskfile.yml:82-88`); `build-binaries`: `parallel.matrix OS_ARCHS: [darwin/amd64 darwin/arm64, freebsd/amd64 freebsd/arm64, linux/amd64 linux/arm64]`, artefato `out/${CI_PROJECT_NAME}-*`, `only: tags` (`:59-74`); `release-oci` com `cosign`, `id_tokens: SIGSTORE_ID_TOKEN: aud: sigstore`, `only: tags` (`:95-111`); `release` com `release-cli` (`:113-123`) · 2026-10-24
Inferência (se houver): (1) `tags: gitlab-org` seleciona runners do grupo gitlab-org; num projeto em `gitlab.com/codeinloop` esse tag deve sair, senão os jobs ficam pendentes. (2) O DO não tem job de cobertura nem `go vet` explícito, e não builda em branch — GATE 2 da spec (vet, cobertura, build amd64/arm64 e empacotamento em toda branch) exige ampliar as `rules`. (3) `go test -race` exige CGO e gcc; a imagem `golang:1.26` (Debian) tem gcc, a `-alpine` não.
Impacto na spec: 0.4 GATE 2, seção 6 (o pipeline não pode ser copiado como está).

FACT-C6 — Empacotamento e publicação com `fleeting-artifact` (DO e Hetzner)
Resposta: Os dois plugins seguem o mesmo roteiro: binários em `out/<nome>-<os>-<arch>` → script move para `dist/<os>/<arch>/plugin` (`arm`→`armv7`, `.exe` no Windows) → `go install .../fleeting-artifact/cmd/fleeting-artifact@latest` → `fleeting-artifact login` com credenciais do CI → `fleeting-artifact release "$CI_REGISTRY_IMAGE:<versão sem v>"`; o DO ainda assina o digest com `cosign sign`.
Evidência:
- DO `ci/release-oci-artifacts.sh:13-37` (conversão de layout), `:41` · `go install "gitlab.com/gitlab-org/fleeting/fleeting-artifact/cmd/fleeting-artifact@${FLEETING_ARTIFACT_VERSION}"` (padrão `latest`), `:45` · `VERSION="${CI_COMMIT_TAG:-0.0.0-bleeding}"`, `:47` · `fleeting-artifact login -username "${CI_REGISTRY_USER}" -password "${CI_REGISTRY_PASSWORD}" "${CI_REGISTRY}"`, `:49-53` · "The 'v' prefix is stripped deliberately ... fleeting's version parser calls strconv.ParseInt on the major component, so an OCI tag must be a bare 'X.Y.Z'" · `IMAGE_DIGEST="$(fleeting-artifact release "${CI_REGISTRY_IMAGE}:${VERSION#v}")"`, `:57` · `cosign sign "${IMAGE_DIGEST}"` · 2026-10-24
- Hetzner `ci/release-oci-artifacts.sh:5-36` · mesmo roteiro, sem cosign; `.gitlab/ci/release.gitlab-ci.yml:12-21` · job `release-oci` em `golang:$GO_VERSION-alpine`, `apk add make git bash`, só em tags de release · 2026-10-24
- Confirmação do parser: fleeting-artifact `pkg/version/parse.go:54-57` · `strconv.ParseInt(parts[idx], 10, 64)` · 2026-10-24
Inferência (se houver): o comentário do DO diz que pipelines sem tag publicam `0.0.0-bleeding`, mas o job está `only: tags`, então isso nunca roda. Ver FACT-C7 sobre publicar em branch.
Impacto na spec: DST-001, DST-002, SEC-006 (DO já resolve assinatura do OCI com cosign keyless; checksums do binário assinados com GPG opcional — `ci/sign-checksums-file.sh:5-15` pula se `GPG_KEY_FILE` não existir).

FACT-C7 — Contrato do `fleeting-artifact` e o que `gitlab-runner fleeting install` precisa
Resposta: `release` lê `<dir>/<os>/<arch>[variant]/plugin` (padrão `./dist`), exige bit de execução, pula plataformas ausentes, empurra uma imagem multi-plataforma, e SEMPRE publica (não há dry-run); o runner instala por `plugin = "<registry>/<repo>/<nome>:<constraint>"` + `gitlab-runner fleeting install` (Runner ≥ 16.11), exigindo tag SemVer `X.Y.Z` sem `v`.
Evidência:
- fleeting-artifact `README.md:24-30` · "placed in a directory following the pattern: `<os>/<arch>[variant]`. The binary name should be `plugin`"; `:32-54` lista `linux/amd64`, `linux/arm64`, `linux/armv7` etc.; `:14-20` · "Plugin versions are expected to follow the Semantic Version 2 specification, but build metadata is not supported" e retag de `latest`, major e minor · 2026-10-24
- `cmd/fleeting-artifact/release/release.go:21` · `c.fs.StringVar(&c.dir, "dir", "./dist", "distribution directory")` (único flag; não há opção de não publicar) · 2026-10-24
- `pkg/releaser/releaser.go:75-97` (tabela de plataformas; `linux/amd64` → `Dir: "linux/amd64"`, `linux/arm64` → `Dir: "linux/arm64"`), `:104-112` (diretório ausente é pulado), `:122` · `return c.Push(ctx, addr, artifacts)`; `:127-129` nome `plugin`/`plugin.exe`; `:173-174` · `"plugin binary needs to be executable"` · 2026-10-24
- `pkg/client/client.go:299-316` · aliases calculados sobre todas as tags SemVer válidas, sem excluir pré-release · 2026-10-24
- `cmd/fleeting-artifact/login/login.go:26-28` · flags `-username`, `-password`, `-password-stdin` · 2026-10-24
- Runner `docs/fleet_scaling/fleeting.md:54-58` (16.11), `:124` · "Run `gitlab-runner fleeting install`.", `:130-141` formatos de `plugin` (`registry.gitlab.com` e `gitlab-org/fleeting/plugins` são defaults; `latest` é a constraint padrão), `:145-150` · "uses the version constraint to find the latest matching version in the remote repository ... When GitLab Runner runs, it uses the version constraint to find the latest matching version that is installed locally"; `:228-234` subcomandos `install`, `list`, `login` · 2026-10-24
- Instalação via imagem: fleeting `plugin/bootstrap.go:18-23,46-111` · subcomando `bootstrap <repo>` copia o binário para `$FLEETING_PLUGIN_PATH` (padrão `/plugins`) em `<repo-escapado>/<versão>`.
- A fleeting-artifact também não tem tags: `@main` = `v0.0.0-20261022043510-eacd6bf42717` (proxy.golang.org) · 2026-10-24
Inferência (se houver): (1) Para "empacotar com fleeting-artifact" em pipeline de branch (GATE 2) sem release, só há duas saídas: publicar uma versão descartável (o `0.0.0-bleeding` do DO) ou testar só a montagem de `dist/` sem chamar `release`. Publicar `0.0.0-bleeding` num repositório sem nenhuma versão real faria `latest` apontar para ele (o cálculo de alias não exclui pré-release — conferir antes; inferência a partir de `client.go:299-316`). Isso é ação externa (registry) e cai em GATE 3/0.6. (2) Fixar `fleeting-artifact@<pseudo-versão>` em vez de `@latest` é coerente com "versões fixas" de 0.6.
Impacto na spec: 0.4 GATE 2, DST-001, 0.6 (decidir o que "empacotamento" significa num pipeline de branch).

FACT-C8 — Harness de integração (para M2; só anotado)
Resposta: Pacote `gitlab.com/gitlab-org/fleeting/fleeting/integration`; o plugin chama `integration.BuildPluginBinary(t, "cmd/<nome>", "<nome>")` e depois `integration.TestProvisioning(t, binary, integration.Config{...})` de dentro de um `_test.go`.
Evidência: fleeting `integration/integration.go:21-42` · `type Config struct { PluginConfig any; ConnectorConfig provider.ConnectorConfig; MaxInstances int; UseExternalAddr bool; SkipExecuteCommand bool }`; `:44-63` · `BuildPluginBinary` roda `go build -o <tmp>/<nome> <target>`; `:65-110` · `TestProvisioning`: apaga tudo, sobe 1–3 instâncias, desce para 1, executa comando por SSH (a menos de `SkipExecuteCommand`), apaga tudo · 2026-10-24. Uso: DO `provider_integration_test.go:25-66` (pula sem `DIGITALOCEAN_TOKEN`; `t.Cleanup` chama `group.Shutdown`; `MaxInstances: 3`, `UseExternalAddr: true`, `ConnectorConfig{Timeout: 10 * time.Minute}`) e `TestInitAgainstAPI` (`:70-97`, só `Init` contra a API).
Inferência (se houver): o `PluginConfig` é serializado com `json.Marshal` (`integration.go:66`), então a struct do plugin precisa serializar sem campos secretos exportados problemáticos — o `t.Cleanup` do DO depende de `Shutdown` apagar instâncias, o que na Magalu não vale (REQ-011); a limpeza de M2 precisará de outro caminho (job de limpeza da seção 6).
Impacto na spec: seção 6 (Integração), M2.

FACT-C9 — Plugin dummy e configs de lint de referência
Resposta: O `main` mínimo é `plugin.Main(&dummy.InstanceGroup{}, plugin.VersionInfo{})`; a fleeting e o Hetzner têm `.golangci` v2 que podem servir de base.
Evidência:
- fleeting `plugin/fleeting-plugin-dummy/cmd/fleeting-plugin-dummy/main.go:1-10` · `plugin.Main(&dummy.InstanceGroup{}, plugin.VersionInfo{})` (versão vazia → `Main` deriva do build info, `plugin/plugin.go:106-137`) · 2026-10-24
- fleeting `.golangci.yml:1-16` · `version: "2"`, `linters: default: standard`, `enable: [errorlint, unused, modernize]`, `disable: [errcheck]`; `Makefile:17-18` · `GOLANGCI_LINT_VERSION := v2.12.2` · 2026-10-24
- Hetzner `.golangci.yaml:1-96` · `version: "2"`, ~45 linters (inclui `gosec`, `errorlint`, `noctx`, `forbidigo` proibindo `fmt.Print*`, `exhaustive` com `default-signifies-exhaustive: true`), formatters `gci` + `goimports`; pre-commit roda `golangci-lint` `rev: v2.15.0` (`.pre-commit-config.yaml:50-53`) · 2026-10-24
- DO: sem arquivo de config; CI usa imagem `golangci/golangci-lint:v2.12.2-alpine` (`.gitlab-ci.yml:43`).
Inferência (se houver): `forbidigo` contra `fmt.Print*` é útil aqui porque stdout é o canal do handshake go-plugin (`plugin/plugin.go:47-48` · "stdout is the go-plugin handshake pipe once serving starts, so errors must not go there").
Impacto na spec: seção 6 (Análise estática), 3.10.

FACT-C10 — CI do Hetzner (multi-arch, cobertura)
Resposta: Hetzner divide a CI em includes, builda multi-arch em MR/default/stable/tag de release (não só tag), mede cobertura com relatório Cobertura e publica OCI só em tag; usa Makefile.
Evidência: Hetzner `.gitlab-ci.yml:1-21` (stages `test/build/upload/release`, includes locais, componente `releaser-pleaser`); `.gitlab/ci/common.gitlab-ci.yml:1-15` (`GO_VERSION: 1.26`, `CGO_ENABLED: 0`, cache de `GOCACHE`); `.gitlab/ci/build.gitlab-ci.yml:1-22` (job `binaries`, `make all`, matriz `OS_ARCHS` incluindo `linux/amd64 linux/arm64`, `rules: .rules:merge_request_or_release`); `.gitlab/ci/test.gitlab-ci.yml:38-49` · `go test -v -timeout=30m -coverprofile=coverage.tmp -covermode count ./...`, filtra `zz_.*.go`, `go run -modfile=tools/go.mod github.com/boumenot/gocover-cobertura`, `coverage: /total:\s+\(statements\)\s+\d+.\d+%/`, `reports: coverage_report: coverage_format: cobertura`; `.gitlab/ci/rules.gitlab-ci.yml:61-82` (regras); `Makefile:33-42` (alvos `out/<nome>-<os>-<arch>` com `GOOS`/`GOARCH` extraídos do nome) · 2026-10-24
Inferência (se houver): o job `test` do Hetzner pega um token real (`hack/get-tmp-hcloud-token.sh`, `test.gitlab-ci.yml:26-35`) — não copiar (0.7: sem nuvem real em M1). O formato de cobertura do Hetzner é o que atende "testes com cobertura" do GATE 2 com relatório visível na MR.
Impacto na spec: 0.4 GATE 2, seção 6 (Cobertura).

FACT-C11 — Licença (LIC-001)
Resposta: DO é MIT com a linha de copyright "Copyright (c) 2024 alexqrid".
Evidência: DO `LICENSE:1-3` · "The MIT License (MIT) / Copyright (c) 2024 alexqrid" (texto MIT padrão, linhas 5-21) · 2026-10-24. Precedente de múltiplas linhas de copyright: Hetzner `LICENSE:1-5` · "Copyright (c) 2015-2024 GitLab B.V." / "Copyright (c) 2024-present Hibox Systems Oy Ab" / "Copyright (c) 2024-present Hetzner Cloud GmbH", mais `NOTICE` ("With regard to the GitLab Software: The MIT License ... Copyright (c) 2015-present GitLab B.V."). A fleeting também tem `LICENSE` + `NOTICE` na raiz.
Inferência (se houver): para LIC-001, manter "Copyright (c) 2024 alexqrid" e acrescentar a linha do novo titular, no formato do Hetzner. Não verifiquei o texto do `LICENSE`/`NOTICE` da fleeting (a dependência é por biblioteca, não por cópia de código).
Impacto na spec: LIC-001 (texto exato da linha a preservar).

---

## Resumo para o Lead

- Interface, `State`, erros nomeados, callback de `Update` e `go 1.26.0`: tudo confirmado (VER-C1..C7).
- Mudam a spec ou o plano de M1:
  1. A fleeting não tem tags: fixar a pseudo-versão `v0.0.0-20261022072814-aac25dbcef04` (VER-C8 → CMP-001/PLT-001).
  2. `Version`/`BuildInfo` efetivos vêm do `VersionInfo` passado a `plugin.Main`, não do `Init` (VER-C2 → REQ-002).
  3. O limiter do Hetzner é backoff por falha em `Increase`/`Decrease`, não rate limit de leituras (VER-C10 → REL-003/D-009/PAT-002).
  4. O `Shutdown` do DO apaga todas as VMs; isso não pode ir para o scaffold (VER-C9 → REQ-011).
  5. A CI do DO só faz lint em MR, não roda vet nem cobertura, só builda em tag e usa o tag de runner `gitlab-org`; `fleeting-artifact release` sempre publica (FACT-C5/C7 → GATE 2 precisa de decisão).
  6. O DO usa Taskfile, não Makefile, e não tem `.golangci.yml` (FACT-C3/C9).
- QST-008: 18.3.0 pelo código e CHANGELOG, 18.4 pela doc (fonte de divergência: `failure_threshold`). Datas por recurso: OCI 16.11, `scale_throttle` 17.0.0, `state_storage` 17.5.0 (Beta), `FF_USE_FLEETING_ACQUIRE_HEARTBEATS` 17.9.0.
