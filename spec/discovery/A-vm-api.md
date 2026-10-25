# Discovery A: API de Virtual Machines da Magalu Cloud (QST-001, QST-002, QST-003 + FACT-A*)

Data de consulta de todas as fontes: 2026-10-24. Nenhuma chamada autenticada à API da Magalu foi feita.

## Fontes e abreviações usadas nas fichas

| Sigla | Fonte | Versão |
|---|---|---|
| **OAS-CLI** | `github.com/MagaluCloud/magalu` → `mgc/sdk/openapi/openapis/virtual-machine.openapi.yaml` (OpenAPI 3.0.3 embutido na CLI `mgc`, já com as customizações da CLI aplicadas) | commit `e072245` (2026-10-19) |
| **OAS-RAW** | mesmo repo → `specs/virtual-machine.jaxyendy.openapi.json` (OpenAPI 3.1.0 "cru" do produto, `$id: https://virtual-machine.jaxyendy.com/openapi.json`) | commit `e072245` |
| **OAS-CUST** | mesmo repo → `openapi-customizations/virtual-machine.openapi.yaml` (overrides da CLI) | commit `e072245` |
| **CLI-DOC** | mesmo repo → `mgc/cli/docs/virtual-machine/instances/*.md` | commit `e072245` |
| **SDK** | `github.com/MagaluCloud/mgc-sdk-go` | commit `24886e5` (2026-10-16) |
| **TF** | `github.com/MagaluCloud/terraform-provider-mgc` (usa `mgc-sdk-go v1.21.1`) | tag `v0.56.0`, commit `d20a7d5` |
| **REF** | https://docs.magalu.cloud/api/virtual-machines (Redocly; idêntica a https://docs.magalu.cloud/docs/devops-tools/apis/virtual-machines). Não expõe link para o JSON/YAML do spec. | renderização de 2026-10-24 |
| **DOCS** | páginas em docs.magalu.cloud (citadas por URL) | 2026-10-24 |

Cópias locais (somente leitura): `<scratchpad>\src\{magalu,mgc-sdk-go,terraform-provider-mgc}`.
Links GitHub equivalentes: `https://github.com/MagaluCloud/magalu/blob/e072245/<caminho>#L<n>`, `https://github.com/MagaluCloud/mgc-sdk-go/blob/24886e5/<caminho>#L<n>`, `https://github.com/MagaluCloud/terraform-provider-mgc/blob/v0.56.0/<caminho>#L<n>`.

Atenção a duas fontes que **não** valem como evidência de literal: (1) a página de conceitos (status-and-states), conforme 0.6 da spec; (2) os mocks dos testes do SDK (`compute/instances_test.go`), que usam corpos como `{"error": "Instance not found"}` escritos pelo autor do teste, não capturados da API.

---

## QST-001

```
QST-001
Resposta: Os literais estão fechados por enum no OpenAPI: `state` ∈ {new, error, running, stopped, suspended, deleted} e `status` ∈ 43 valores snake_case (provisioning, creating, completed, deleting, deleted, *_pending, *_error…); Terraform e a doc de troubleshooting divergem do OpenAPI em 8 valores (listados abaixo).
Evidência:
  (a) OAS-CLI virtual-machine.openapi.yaml:3516-3525 · "InstanceV1State: type: string … enum: - new - error - running - stopped - suspended - deleted" · 2026-10-24
  (b) OAS-CLI virtual-machine.openapi.yaml:3526-3572 · "InstanceV1Status: … enum: - attaching_nic - attaching_nic_error - detaching_nic - attach_nic_pending - detach_nic_pending - detaching_nic_error - provisioning - creating - creating_error - creating_error_gpu - creating_network_error - creating_error_quota - creating_error_quota_ram - creating_error_quota_vcpu - creating_error_quota_disk - creating_error_quota_instance - creating_error_quota_floating_ip - creating_error_quota_network - completed - retyping_pending - retyping - retyping_confirmed - retyping_error - retyping_error_quota_ram - retyping_error_quota_vcpu - retyping_error_quota - stopping_pending - stopping - stopping_error - suspending_pending - suspending - suspending_error - rebooting_pending - rebooting - rebooting_error - starting_pending - starting - starting_error - deleting_pending - deleting - deleting_error - deleting_network_error - deleted" · 2026-10-24
      Os mesmos enums aparecem inline em InstanceV1Response (status :3385, state :3432) e na listagem PaginateListInstanceV1Response (status :4429, state :4476). OAS-RAW specs/virtual-machine.jaxyendy.openapi.json:3977-4036 traz enums idênticos.
  (c) OAS-CLI :3512-3513 (exemplo de InstanceV1Response) · "state: running / status: completed" · 2026-10-24
  (d) OAS-CLI :503-525 (POST /v1/instances, description) · "An instance is ready for you to use when it's in the running state." · 2026-10-24
  (e) SDK cmd/examples/compute/main.go:479 e :492 · "for instance.State != \"running\" {" … "for instance.Status != \"completed\" {" · 2026-10-24
  (f) TF mgc/virtualmachines/resource_instances.go:60-98 · const InstanceStatus = "attaching_nic", "detaching_nic", "attach_nic_pending", "detach_nic_pending", "provisioning", "creating", "creating_error", "creating_error_capacity", "creating_network_error", "creating_error_quota", "creating_error_quota_ram", "creating_error_quota_vcpu", "creating_error_quota_disk", "creating_error_quota_instance", "creating_error_quota_floating_ip", "creating_error_quota_network", "completed", "retyping_pending", "retyping", "retyping_confirmed", "retyping_error", "retyping_error_quota_ram", "retyping_error_quota_vcpu", "retyping_error_quota", "stopping_pending", "stopping", "suspending_pending", "suspending", "rebooting_pending", "rebooting", "starting_pending", "starting", "deleting_pending", "deleting", "deleting_error", "deleting_network_error", "deleted" (37 valores) · 2026-10-24
  (g) TF resource_instances.go:42-58 (errorStatus) · creating_error, creating_network_error, creating_error_capacity, creating_error_quota{,_ram,_vcpu,_disk,_instance,_floating_ip,_network}, retyping_error{,_quota_ram,_quota_vcpu,_quota}, deleting_error · 2026-10-24
  (h) TF resource_instances.go:505 e :569 · "r.waitUntilInstanceStatusMatches(ctx, createdID, StatusCompleted)" / "r.waitUntilInstanceStatusMatches(ctx, data.ID.ValueString(), StatusDeleted)" — após o DELETE o TF espera status "deleted" e, em :573, aceita 404 ("if e.StatusCode == http.StatusNotFound { return }") · 2026-10-24
  (i) SDK compute/instances.go:60-61 · "Status string `json:\"status\"`" / "State string `json:\"state\"`" — o SDK não define constantes de status/state para instância (apenas para imagem, compute/images.go:51-59) · 2026-10-24
  (j) DOCS https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity · "a API retorna error.slug e error.message relacionados a capacity (ex.: creating_error_capacity , retyping_error_capacity )" · 2026-10-24
  (k) REF https://docs.magalu.cloud/api/virtual-machines · a página renderizada NÃO lista enum para status/state; só mostra o exemplo "\"state\": \"running\"", "\"status\": \"completed\"" · 2026-10-24

Divergências entre fontes (reportadas, sem escolha):
  - No OAS (CLI e RAW) e ausentes no TF: attaching_nic_error, detaching_nic_error, creating_error_gpu, stopping_error, suspending_error, rebooting_error, starting_error.
  - No TF e ausente no OAS: creating_error_capacity (também citado em DOCS/capacity como slug).
  - Só em DOCS/capacity, ausente de OAS e TF: retyping_error_capacity.
  - Não há literal "pending" isolado nem "resizing"; "Pendente" e "Redimensionando" da página de conceitos correspondem a famílias `*_pending` e `retyping*`.

Mapeamento literal → linhas da tabela 4.2 (a coluna "linha 4.2" é inferência de encaixe; os literais são evidência):
  | Linha 4.2 | state | status |
  |---|---|---|
  | creating ("Criando, Pendente, Ligando") | new | provisioning, creating, starting_pending, starting |
  | running ("Ligado, sem operação em curso") | running | completed |
  | deleting ("Excluindo") | (qualquer) | deleting_pending, deleting |
  | deleted ("VM não encontrada") | deleted | deleted — além de HTTP 404 |
  | error/stopped/suspended → running + Heartbeat não saudável | error, stopped, suspended | stopping_pending, stopping, suspending_pending, suspending, rebooting_pending, rebooting, retyping_pending, retyping, retyping_confirmed |

Literais que NÃO cabem em nenhuma linha atual (sinalizados):
  - Falha de criação: creating_error, creating_error_gpu, creating_network_error, creating_error_quota, creating_error_quota_{ram,vcpu,disk,instance,floating_ip,network}, creating_error_capacity (só TF). Não são "creating" (a VM não vai sair dali) nem há linha de "erro de criação".
  - Falha de operação: stopping_error, suspending_error, rebooting_error, starting_error, retyping_error, retyping_error_quota{,_ram,_vcpu}, retyping_error_capacity (só DOCS), attaching_nic_error, detaching_nic_error.
  - Falha de exclusão: deleting_error, deleting_network_error (nem deleting nem deleted).
  - Operações de NIC em curso: attaching_nic, detaching_nic, attach_nic_pending, detach_nic_pending.
  - state=new combinado com status diferente de provisioning/creating, e state=running com status ≠ completed (ex.: running + rebooting): 4.2 trata status e state em linhas separadas sem regra de precedência.
Inferência (se houver):
  - INFERÊNCIA: "sem operação em curso" = status `completed` — o par (running, completed) é o que o exemplo do OAS, o exemplo do SDK e o TF tratam como "pronto", mas nenhuma fonte define `completed` assim por escrito.
  - INFERÊNCIA: `state=new` corresponde a VM ainda não ligada pela primeira vez; o OAS não descreve o significado de cada valor.
  - INFERÊNCIA: o TF esperar `status=deleted` após o DELETE sugere que a API continua devolvendo a VM por algum tempo com status/state `deleted` (soft delete) antes de responder 404; nenhuma fonte diz por quanto tempo nem se `GET /v1/instances` (listagem) inclui VMs `deleted`.
  - INFERÊNCIA: os status `creating_error*` provavelmente vêm com `state=error` e com o campo `error {slug, message}` preenchido (o exemplo do OAS :3495-3498 mostra error.slug numa instância), mas nenhuma fonte documenta a combinação.
  - O que fecharia a parte não escrita: observar (sem custo extra, dentro de M2 autorizado) GET /v1/instances/{id} e GET /v1/instances?name=… em intervalos durante uma criação e logo após um DELETE, registrando os pares (state, status).
Impacto na spec: 4.2 (substituir nomes PT pelos literais; adicionar linha "deleted" para state/status `deleted`; decidir destino de `creating_error*`, `*_error`, `deleting_error`, `deleting_network_error` e NIC ops; definir precedência status×state), REQ-006, REQ-008 (lista "Erro/Desligado/Suspenso" → error/stopped/suspended), REQ-009 (`creating_error*` provavelmente deve antecipar o timeout), REQ-010 (slug em `instance.error.slug`, ver FACT-A6), 4.1 linha Heartbeat, seção 9 (VM apagada manualmente), D-007.
```

## QST-002

```
QST-002
Resposta: Não dá para fechar com fontes públicas: o OpenAPI, a CLI, o SDK e a documentação só dizem "name of the instance" / "Filtra pelo nome da instância", sem afirmar se é igualdade exata, prefixo ou substring; além disso, a referência renderizada (Redocly) nem lista o parâmetro `name`.
Evidência:
  (a) OAS-CLI virtual-machine.openapi.yaml:424-433 (GET /v1/instances) · "- name: name / in: query / description: name of the instance / required: false / schema: anyOf: - type: string … nullable: true" · 2026-10-24
  (b) OAS-RAW specs/virtual-machine.jaxyendy.openapi.json:604-620 (operationId list_instances_v1_v1_instances_get, :560) · "\"name\": \"name\", … \"description\": \"name of the instance\"" · 2026-10-24
  (c) SDK compute/instances.go:279-281 · "if opts.Name != nil { q.Add(\"name\", *opts.Name) }" (sem doc de semântica; ListOptions :233-239 só tem "Name *string") · 2026-10-24
  (d) CLI-DOC mgc/cli/docs/virtual-machine/instances/list.md · "--name string              name of the instance" · 2026-10-24
  (e) DOCS https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/list-instances · "name ( string ) : Filtra pelo nome da instância" · 2026-10-24
  (f) REF https://docs.magalu.cloud/api/virtual-machines · lista para GET /v1/instances apenas "_limit … _offset … _sort … expand" — sem `name` · 2026-10-24
  (g) TF mgc/virtualmachines/datasource_instances.go:111 · "r.vmInstance.ListAll(ctx, vmSDK.InstanceFilterOptions{})" — o TF nunca usa o filtro por nome · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: a ausência de `name` na REF e sua presença no OAS-RAW/CLI indicam que a REF está defasada em relação ao spec do produto; não há como confirmar sem chamada real.
  - Chamada mínima que fecha a questão (leitura, sem custo, requer API key de leitura `virtual-machine.read` e OK de Danilo): numa conta com ao menos uma VM de nome conhecido, p.ex. "abc-123", executar `GET https://api.magalu.cloud/br-se1/compute/v1/instances?name=abc-123`, `?name=abc` (prefixo), `?name=bc-12` (substring) e `?name=ABC-123` (caixa), com header `x-api-key` e `x-api-version: 1.1`, comparando `meta.page.total`. Equivalente CLI: `mgc virtual-machine instances list --name abc`.
  - Independente da resposta: como o filtro por label é feito no cliente (CON-004), um filtro por prefixo ou substring só amplia o conjunto que o plugin precisa refiltrar; se for exato, o plugin não pode usá-lo para listar o grupo (nomes têm sufixo único) e precisa listar tudo e filtrar localmente. INFERÊNCIA.
Impacto na spec: REQ-006, CON-004 (dizer "filtro por nome com semântica não documentada; o plugin filtra nome-prefixo + label no cliente"), REQ-003, SEC-003, 4.5 linha "Listar instâncias".
```

## QST-003

```
QST-003
Resposta: Não há limite de requisições documentado para a API de Virtual Machines (nem limite genérico das APIs da Magalu); o único limite publicado é do Object Storage (3.000 req/s por tenant), e a única base para tratar 429 é o comportamento dos clientes oficiais (o SDK repete 429 e 5xx com backoff exponencial sem ler Retry-After).
Evidência:
  (a) OAS-CLI virtual-machine.openapi.yaml e OAS-RAW specs/virtual-machine.jaxyendy.openapi.json · nenhuma ocorrência de "429" (grep, 0 hits); respostas declaradas de GET/POST/DELETE /v1/instances são só 200/201/204, 400, 404, 409, 422, 500 (:461-496 para GET, :535-621 para POST, :1014-1045 para DELETE) · 2026-10-24
  (b) REF https://docs.magalu.cloud/api/virtual-machines · sem "429", "Retry-After", "rate limit" (grep no HTML baixado); em contraste, https://docs.magalu.cloud/api/kubernetes declara "429 Too Many Requests" nas respostas · 2026-10-24
  (c) DOCS, varredura dos 1.074 URLs do https://docs.magalu.cloud/sitemap.xml por "rate limit", "Retry-After", "X-RateLimit", "limite de requisi", "requests per", "429": o único limite numérico de taxa está em https://docs.magalu.cloud/docs/storage/object-storage/additional-explanations/product-limits · "Taxa de Requisições (Rate Limit) : O serviço possui um limite global de 3.000 requisições por segundo por tenant solicitante … válido para todas as operações." (escopo: Object Storage) · 2026-10-24
  (d) SDK internal/retry/retry.go:8-10 · "func ShouldRetry(statusCode int) bool { return statusCode >= 500 || statusCode == 429 }" · 2026-10-24
  (e) SDK internal/retry/retry.go:12-15 · "multiplier := math.Pow(backoffFactor, float64(attempt)); return min(initialInterval*time.Duration(multiplier), maxInterval)" — sem jitter, sem Retry-After · 2026-10-24
  (f) SDK client/client.go:15-18 · "DefaultMaxAttempts = 3 / DefaultInitialInterval = 1 * time.Second / DefaultMaxInterval = 30 * time.Second / DefaultBackoffFactor = 2.0" · 2026-10-24
  (g) SDK internal/http/client.go:123-172 · loop de tentativas: erro de rede → "lastError = err; continue"; status não-2xx → "if !retry.ShouldRetry(resp.StatusCode) { return nil, lastError }; continue"; respeita ctx.Done() entre tentativas (:127-132). Vale para todos os métodos, inclusive POST /v1/instances (Create, compute/instances.go:333-347) · 2026-10-24
  (h) SDK internal/http/client.go:186 · "return nil, &client.RetryError{LastError: lastError, Retries: c.RetryConfig.MaxAttempts}" · 2026-10-24
  (i) SDK README.md:612-622 · exemplo "case 429: log.Fatal(\"Rate limit exceeded\")" — reconhece 429, sem citar limite · 2026-10-24
  (j) TF mgc/provider.go:210-214 · "sdk.NewMgcClient( sdk.WithAPIKey(…), sdk.WithBaseURL(sdkUrl), sdk.WithUserAgent(…))" — usa a política padrão do SDK (3 tentativas); não há tratamento próprio de 429 em mgc/virtualmachines; polling de status a cada 10 s (resource_instances.go:719 "case <-time.After(10 * time.Second):") · 2026-10-24
  (k) CLI magalu mgc/core/http/http_retry.go:18-22, 96-101 · retryer da CLI: 5 tentativas, espera inicial 100 ms dobrando, só para "res.StatusCode >= 500" e timeout/ECONNRESET — não repete 429 · 2026-10-24
  (l) CLI magalu mgc/core/http/refresh.go:30-41 · "It also tries to parse Retry-After response header when a http.StatusTooManyRequests (HTTP Code 429) is found" — usado só no fluxo de autenticação (mgc/core/auth/auth.go:600) · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: o fato de a CLI ler Retry-After em 429/503 no fluxo de auth sugere que o gateway da Magalu pode mandar esse header, mas nenhuma fonte afirma que a API de VM o envia.
  - INFERÊNCIA (risco para REL-002): o SDK repete POST /v1/instances em 5xx, 429 e erro de rede; se a primeira tentativa tiver sido aceita no servidor e só a resposta se perdeu, o retry cria uma segunda VM. Se o plugin usar o SDK, deve criar com RetryConfig MaxAttempts=1 (ou cliente próprio) e reconciliar por nome/label.
  - Como fechar: pergunta ao suporte da Magalu (ação humana, requer OK de Danilo, 0.6) — "Qual o limite de requisições por tenant/API key para https://api.magalu.cloud/{região}/compute/v1/*? A resposta 429 traz Retry-After ou cabeçalhos X-RateLimit-*?". Alternativa observacional sem forçar limite: registrar os headers de resposta (sem logar a API key) das leituras que o Discovery fizer no GATE 0.
Impacto na spec: REL-001 (o backoff do SDK não tem jitter nem Retry-After; definir se o plugin envolve o SDK ou implementa o próprio), REL-002 (desligar retry do SDK no Create), REL-003 (o limiter do plugin terá valor default arbitrário, documentado como tal), QST-003 permanece aberta para o suporte.
```

---

## Fatos para o fake client

```
FACT-A1 — Listagem de instâncias
Resposta: GET {base}/compute/v1/instances com query `_limit` (padrão 50, máx. 1000 no OAS), `_offset` (padrão 0), `_sort` (padrão "created_at:asc"), `name`, `expand` (image, machine-type, machine-types, network, labels) e header obrigatório `x-api-version` (padrão "1.1"); resposta `{"meta":{"page":{"limit","offset","count","total"}},"instances":[InstanceV1Response…]}`.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:394-404 · "name: _limit … maximum: 1000 … default: 50" · 2026-10-24
  OAS-CLI :405-414 · "name: _offset … maximum: 2147483647 … default: 0" · 2026-10-24
  OAS-CLI :415-423 · "name: _sort … pattern: ^(^[\w-]+:(asc|desc)(,[\w-]+:(asc|desc))*)?$ … default: created_at:asc" · 2026-10-24
  OAS-CLI :434-447 · "name: expand … 'You can get more detailed info about: [''image'', ''machine-type'', ''machine-types'', ''network'', ''labels''] ' … type: array … default: []" · 2026-10-24
  OAS-CLI :448-458 · "name: x-api-version / in: header / required: true … default: '1.1'" (vem de OAS-CUST :16-21; OAS-RAW não tem x-api-version e tem "x-tenant-id" obrigatório — header do gateway interno) · 2026-10-24
  OAS-CLI :3820-3846 · "Meta: … page: … limit … offset … count … total … required: - limit - offset - count - total" · 2026-10-24
  SDK compute/instances.go:252-283 · path "/v1/instances", "req.Header.Set(VmInstanceHeaderVersionName, VmInstanceHeaderVersion)" (= "x-api-version" / "1.1", :28-29), "_limit", "_offset", "_sort", "expand" (unidos por vírgula: strings.Join(expandStrs, \",\")), "name" · 2026-10-24
  SDK compute/instances.go:296-328 · ListAll: "limit := 50" e "if len(response.Instances) < limit { break }" (não usa meta.page.total) · 2026-10-24
  SDK compute/types.go:13-23 · "type Meta struct { Page Page `json:\"page\"` }" / Page{Offset, Limit, Count, Total} · 2026-10-24
  DIVERGÊNCIA — REF https://docs.magalu.cloud/api/virtual-machines · "_limit integer ( Limit ) <= 2147483647 Default: 50 … expand Array of strings ( Expand ) Default: \"\" You can get more detailed info about: ['image', 'machine-type', 'machine-types', 'network']" (sem máx. 1000, sem 'labels', sem `name`) · 2026-10-24
Inferência (se houver): INFERÊNCIA: o SDK manda `expand=network,image` como um único valor separado por vírgula, enquanto o OAS declara `type: array` (que em OpenAPI 3 com style=form/explode=true seria `expand=network&expand=image`). Ambos os formatos podem funcionar; o fake deve aceitar o formato que o plugin enviar. Não confirmado.
Impacto na spec: REQ-006, 4.5.
```

```
FACT-A2 — Campos da instância (labels, rede, IPv4 privado e público)
Resposta: Cada instância traz `id`, `name`, `status`, `state`, `created_at`, `updated_at`, `ssh_key_name`, `availability_zone`, `machine_type`, `image`, `user_data`, `labels` (array de string, nullable), `error` ({slug, message}, nullable) e `network`; com `expand=network` a rede vem como `{vpc:{id,name}, interfaces:[{id, name, security_groups:[string], primary:bool, associated_public_ipv4:string|null, ip_addresses:{private_ipv4, public_ipv6}}]}`; sem expand, só `{interfaces:[{id}]}` (ou `{ports:[{id}]}` na forma V1).
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:3360-3515 · InstanceV1Response, "labels: anyOf: - type: array items: type: string … nullable: true", "error: anyOf: - $ref: '#/components/schemas/ErrorMessageV1' nullable: true", "required: - id - machine_type - image - status - state - created_at" · 2026-10-24
  OAS-CLI :3465-3472 · "network: anyOf: - $ref: NetworkPortsV1 - $ref: NetworkPortsNew - $ref: NetworkPortsV1Expand - $ref: NetworkPortsNewExpand" · 2026-10-24
  OAS-CLI :3957-4001 · NetworkPortsNewExpand: "vpc … VpcV1Expand", "interfaces … id, name, security_groups (default: []), primary (default: true), associated_public_ipv4 (nullable), ip_addresses → IpAddressNewExpand" · 2026-10-24
  OAS-CLI :3644-3657 · "IpAddressNewExpand: … private_ipv4 … nullable: true / public_ipv6 … nullable: true" · 2026-10-24
  OAS-CLI :3937-3956 · "NetworkPortsNew: … interfaces: … items … id" · 2026-10-24
  OAS-CLI :4022-4067 · NetworkPortsV1Expand (forma antiga): "ports … ipAddresses: publicIpAddress / privateIpAddress / ipV6Address" (camelCase) · 2026-10-24
  SDK compute/instances.go:181-202 · "PrivateIpv4 string `json:\"private_ipv4\"`", "PublicIpv6 string `json:\"public_ipv6,omitempty\"`", "AssociatedPublicIpv4 *string `json:\"associated_public_ipv4,omitempty\"`", "Primary *bool `json:\"primary\"`", "Interfaces *[]NetworkInterface `json:\"interfaces,omitempty\"`" · 2026-10-24
  SDK compute/instances.go:55-70 · Instance{… Labels *[]string `json:\"labels\"`; Error *Error `json:\"error,omitempty\"`} · 2026-10-24
  SDK compute/instances.go:20-24 · constantes de expand: "image", "machine-type", "network" (não há constante para "labels"; o tipo é string, então InstanceExpand("labels") é possível) · 2026-10-24
  TF mgc/virtualmachines/datasource_instance.go:219 e :226-235 · Get com expand {network, image, machine-type}; "PublicIPv4: types.StringPointerValue(iface.AssociatedPublicIpv4), LocalIPv4: types.StringValue(iface.IpAddresses.PrivateIpv4)"; :248-249 lê "instance.Labels" sem pedir expand=labels · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: com `x-api-version: 1.1` a API devolve as formas "New" (`interfaces`, snake_case) — é o que o SDK decodifica; a forma V1 (`ports`, camelCase) seria da versão anterior. Nenhuma fonte liga explicitamente versão ↔ schema.
  - NÃO RESOLVIDO: se `labels` vem preenchido sem `expand=labels`. O OAS lista `labels` como opção de expand; o TF lê labels sem pedir esse expand. O fake deve suportar os dois casos; a chamada real que fecha: GET /v1/instances/{id} com e sem `expand=labels` numa VM criada com labels.
  - INFERÊNCIA: o IPv4 público fica em `interfaces[].associated_public_ipv4` da interface `primary: true`; não existe campo `public_ipv4` em `ip_addresses`.
Impacto na spec: REQ-003, REQ-006, REQ-007, CST-003, CON-004.
```

```
FACT-A3 — Detalhe de instância e comportamento para instância inexistente
Resposta: GET {base}/compute/v1/instances/{id} (header `x-api-version: 1.1`, `expand` opcional na API) devolve InstanceV1Response; para inexistente o OAS declara 404 "Instance Not Found Exception" com corpo ExceptionModel `{slug, message, details}`; nenhuma fonte traz exemplo literal do corpo 404 nem o slug usado.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:807-866 · "/v1/instances/{id}: get: … name: expand … required: true … default: - network - image - machine-type" (default e required vêm de OAS-CUST :22-37, customização da CLI) · 2026-10-24
  OAS-RAW specs/virtual-machine.jaxyendy.openapi.json:1071-1083 · expand no GET por id: "\"required\": false … \"default\": []" · 2026-10-24
  OAS-CLI :938-943 · "'404': description: Instance Not Found Exception … $ref: '#/components/schemas/ExceptionModel'" · 2026-10-24
  OAS-CLI :2636-2652 · "ExceptionModel: … slug: type: string … message: type: string … details: type: object … required: - slug - message - details" · 2026-10-24
  SDK compute/instances.go:352-379 · Get: path fmt.Sprintf("/v1/instances/%s", id), seta x-api-version, expand por vírgula · 2026-10-24
  SDK internal/http/client.go:165-170 · "if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices { lastError = client.NewHTTPError(resp); if !retry.ShouldRetry(resp.StatusCode) { return nil, lastError }" — 404 não é repetido · 2026-10-24
  SDK client/errors.go:10-15 · "type HTTPError struct { StatusCode int; Status string; Body []byte; Response *http.Response }" — corpo bruto, não decodificado · 2026-10-24
  TF mgc/virtualmachines/resource_instances.go:571-575 · "case *clientSDK.HTTPError: if e.StatusCode == http.StatusNotFound { return }" · 2026-10-24
Inferência (se houver): INFERÊNCIA: após DELETE, o GET pode responder 200 com status/state `deleted` por um período antes do 404 (ver QST-001 item h). O fake deve modelar as duas fases. Corpo 404 real (slug) só por chamada real: GET /v1/instances/00000000-0000-0000-0000-000000000000.
Impacto na spec: 4.2 (linha deleted), REQ-005, REQ-008, seção 9.
```

```
FACT-A4 — Exclusão e `delete_public_ip`
Resposta: DELETE {base}/compute/v1/instances/{id}?delete_public_ip=<bool>; o parâmetro é de query, boolean, opcional, padrão `false`; sucesso = 204 sem corpo; 404 para inexistente.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:1004-1012 · "name: delete_public_ip / in: query / description: Flag default value false. / required: false / schema: type: boolean … default: false" · 2026-10-24
  OAS-CLI :1014-1015 · "'204': description: Successful Response" · 2026-10-24
  OAS-CLI :968-990 · "Deletes permanently an instance … The attached ports will be deleted as well. … The attached volumes will be detached." · 2026-10-24
  OAS-RAW specs/virtual-machine.jaxyendy.openapi.json:1199-1208 · idem ("\"default\": false") · 2026-10-24
  REF https://docs.magalu.cloud/api/virtual-machines · "delete_public_ip … Flag default value false." (boolean, default false) · 2026-10-24
  SDK compute/instances.go:384-401 · "q.Add(\"delete_public_ip\", strconv.FormatBool(deletePublicIP))" — sempre envia o parâmetro; não seta x-api-version · 2026-10-24
  TF mgc/virtualmachines/resource_instances.go:562-563 · "//false = not remove public ip / err := r.vmInstances.Delete(ctx, data.ID.ValueString(), false)"; :288 "when deleting the instance the Public IPv4 will not be deleted and charges may apply." · 2026-10-24
  CLI-DOC instances/delete.md · "--delete-public-ip   Delete Public Ip: Flag default value false." · 2026-10-24
Inferência (se houver): INFERÊNCIA: o DELETE é assíncrono (204 imediato, VM passa por deleting_pending/deleting até deleted), por isso o TF faz polling depois. Não documentado.
Impacto na spec: REQ-005, CST-002, REL-002.
```

```
FACT-A5 — Log de boot (REQ-009)
Resposta: GET {base}/compute/v1/instances/{id}/init-logs?max-lines-count=<n> (1–5000, padrão 50) devolve `{"logs": [string, …]}` (linhas mais recentes); os logs não sobrevivem a stop/start/reboot.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:1050-1075 · "/v1/instances/{id}/init-logs: get: … description: Retrieve instance init log output. … name: max-lines-count / in: query / description: max lines returned for newly until older logs … maximum: 5000 … default: 50" · 2026-10-24
  OAS-CLI :3804-3819 · "LogsOutputResponse: … logs: type: array items: type: string … required: - logs … example: logs: - FAKE CONSOLE OUTPUT - ANOTHER - LAST LINE" · 2026-10-24
  OAS-CLI :1076 e :1128 · respostas declaradas só '200' e '422' (sem 404 declarado) · 2026-10-24
  SDK compute/instances.go:204-207 e :534-558 · "type InitLogResponse struct { Logs []string `json:\"logs\"` }"; path "/v1/instances/%s/init-logs"; "q.Add(\"max-lines-count\", …)" · 2026-10-24
  DOCS https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs · "Endpoint GET /v1/instances/{id}/init-logs … max-lines-count Não Número máximo de linhas (1–5000). Padrão: 50" e "Os logs de inicialização ( init logs ) não são persistentes após o desligamento ou reinicialização da instância." · 2026-10-24
  DIVERGÊNCIA — a mesma página DOCS lista "Headers obrigatórios … x-tenant-id Identificador do tenant atual / Authorization Token de autenticação Bearer" (ver FACT-A7) · 2026-10-24
  REF https://docs.magalu.cloud/api/virtual-machines · a operação init-logs não aparece na referência renderizada · 2026-10-24
Inferência (se houver): INFERÊNCIA: o OAS não declara 404 para init-logs; o comportamento para VM inexistente ou ainda em provisioning (antes de existir console) não está documentado; o fake deve permitir erro e lista vazia.
Impacto na spec: REQ-009, 4.5.
```

```
FACT-A6 — Formato de erro e slugs de quota/capacidade
Resposta: Há dois lugares distintos: (1) erros HTTP síncronos têm corpo ExceptionModel com `slug`, `message` e `details` no nível raiz (não aninhado em `error`); (2) a instância tem um campo `error` ({slug, message}) que carrega falhas assíncronas; os slugs de quota documentados usam prefixo `create_error_quota*`, enquanto os status usam `creating_error_quota*`.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:2636-2652 · "ExceptionModel: type: object properties: slug … message … details: type: object … required: - slug - message - details" (referenciado em 400/404/409/500 de todas as operações de instância) · 2026-10-24
  OAS-CLI :2620-2635 · "ErrorMessageV1: … message … slug … required: - slug - message / example: message: Unauthorized / slug: Unauthorized" · 2026-10-24
  OAS-CLI :3480-3483 e :3495-3498 · InstanceV1Response "error: anyOf: - $ref: '#/components/schemas/ErrorMessageV1'"; exemplo "error: message: An error occurred while creating your instance. Please try again later or contact support for assistance. / slug: create_instance.keypair.not_found" · 2026-10-24
  OAS-CLI :2731-2743 · HTTPValidationError (422) · 2026-10-24
  DOCS https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/quota · "a API retorna error.slug e error.message relacionados a quota (ex.: create_error_quota , create_error_quota_vcpu , create_error_quota_instance, etc.)" · 2026-10-24
  DOCS https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity · "a API retorna error.slug e error.message relacionados a capacity (ex.: creating_error_capacity , retyping_error_capacity )" · 2026-10-24
  SDK compute/instances.go:72-76 · "type Error struct { Message string `json:\"message\"`; Slug string `json:\"slug\"` }" · 2026-10-24
  SDK client/errors.go:10-15 · HTTPError guarda Body []byte bruto; o SDK não decodifica slug do corpo HTTP · 2026-10-24
  TF mgc/virtualmachines/resource_instances.go:728-733 · "if currentStatus.IsError() { if instance.Error != nil && instance.Error.Message != \"\" { return nil, fmt.Errorf(\"%s\", instance.Error.Message) }" · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: "error.slug" na doc de troubleshooting provavelmente se refere ao campo `error.slug` da instância (falha assíncrona após POST 201) e não ao corpo HTTP; as fontes não dizem se quota esgotada é rejeitada já no POST (corpo ExceptionModel com `slug` na raiz) ou só aparece depois no status/`error` da VM. O plugin precisa tratar os dois.
  - Os slugs da doc (create_error_quota*) e os status do OAS (creating_error_quota*) podem ser namespaces diferentes ou erro de digitação na doc; não há fonte que decida.
  - Nenhuma fonte traz exemplo de corpo de 429 para a API de VM.
Impacto na spec: REQ-010 (o texto "error.slug" precisa citar os dois lugares), REQ-009, seção 9 (quota no meio de Increase).
```

```
FACT-A7 — URLs base por região e header de autenticação
Resposta: Base = `https://api.magalu.cloud/{região}/compute` com região `br-se1` ou `br-ne1` (SDK e OAS); autenticação por API key no header `x-api-key`; a referência Redocly mostra `br-ne-1` para NE1 e a página de init-logs mostra `x-tenant-id` + `Authorization: Bearer`, divergindo.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:5054-5076 · "servers: - url: https://{env}/{region}/compute … region: … default: br-se1 enum: - br-ne1 - br-se1 / env: … default: api.magalu.cloud" · 2026-10-24
  SDK client/regions.go:8-17 · "BrNe1 MgcUrl = \"https://api.magalu.cloud/br-ne1\" / BrSe1 MgcUrl = \"https://api.magalu.cloud/br-se1\" / BrMgl1 MgcUrl = \"https://api.magalu.cloud/br-se-1\"" · 2026-10-24
  SDK compute/client.go:13-15 e :43-45 · "DefaultBasePath = \"/compute\"" / "mgc_http.NewRequest(c.GetConfig(), ctx, method, DefaultBasePath+path, &body)" · 2026-10-24
  SDK client/client.go:40 · default "BaseURL: BrSe1" · 2026-10-24
  SDK internal/http/client.go:73-78 · "if c.JWToken != \"\" { req.Header.Set(\"Authorization\", c.JWToken) } / if c.APIKey != \"\" { req.Header.Set(\"X-API-Key\", c.APIKey) }" · 2026-10-24
  CLI magalu mgc/sdk/openapi/operation.go:607-615 · "case apiKeyAuthMethod: … req.Header.Set(\"x-api-key\", apiKey)" (e Bearer no caso de login OAuth, :629) · 2026-10-24
  TF mgc/utils/regions.go:18-23 · ENV_PROD: "br-ne1": client.BrNe1, "br-mgl1": client.BrMgl1, "br-se1": client.BrSe1 · 2026-10-24
  DOCS https://docs.magalu.cloud/docs/devops-tools/apis/auth · "Para se autenticar nas APIs basta passar a API Key no header x-api-key nas requisições. … REGION por uma localidade válida, que pode ser: br-ne1 ou br-se1 Exemplo: curl --location 'https://api.magalu.cloud/REGION/compute/v1/instances'" · 2026-10-24
  DIVERGÊNCIA — REF https://docs.magalu.cloud/api/virtual-machines (HTML) · "https://api.magalu.cloud/br-se1/compute" (27×) e "https://api.magalu.cloud/br-ne-1/compute" (27×) · 2026-10-24
  DIVERGÊNCIA — DOCS init-logs · "x-tenant-id: seu-tenant-id / Authorization: Bearer $ACCESS_TOKEN" · 2026-10-24
  OAS-CLI :501-502, :625-626, :966-967, :1048-1049 · "security: - OAuth2: - virtual-machine.read" (GET) e "- virtual-machine.write" (POST/DELETE) — escopos OAuth do produto (útil para QST-004, não confirma o nome mostrado no console de API keys) · 2026-10-24
Inferência (se houver): INFERÊNCIA: `br-ne-1` na REF é erro tipográfico da página (SDK, OAS, TF e a página de auth usam `br-ne1`); `x-tenant-id` + Bearer é o caminho de token OAuth/gateway interno (o OAS-RAW exige `x-tenant-id`), não o de API key. Ambos não confirmados por chamada.
Impacto na spec: REQ-012, SEC-001 (header `x-api-key` nunca logado; o SDK loga "apiKey","redacted" em internal/http/client.go:69-71), QST-004 (escopos virtual-machine.read/write como pista), 4.3 `region`.
```

```
FACT-A8 — Criação (bônus, toca QST-011; não pedido, registrado para o Lead)
Resposta: POST {base}/compute/v1/instances responde 201 `{"id": "<uuid>"}`; o OAS afirma que `user_data` deve ser Base64.
Evidência:
  OAS-CLI virtual-machine.openapi.yaml:503-525 · "- The user data must be a Base64 encoded string." · 2026-10-24
  OAS-CLI :535-540 · "'201': … $ref: '#/components/schemas/CreateResponse'" ; SDK compute/instances.go:333-346 decodifica "struct{ ID string }" · 2026-10-24
  OAS-CLI :3515 · exemplo "user_data: some_base_64_str" · 2026-10-24
Inferência (se houver): nenhuma.
Impacto na spec: QST-011 (encoding de user_data), REQ-004, SEC-002.
```
