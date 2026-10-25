# Discovery B — criação de VM, API keys, tags, rede

Data de consulta de todas as fontes: 2026-10-24.

Fontes e versões lidas:
- `mgc-sdk-go` clone raso em HEAD `24886e5` (2026-10-16), que é a tag `v1.22.0-beta.1`. Os arquivos de `v1.21.1` (último release estável) foram baixados para comparação de `https://raw.githubusercontent.com/MagaluCloud/mgc-sdk-go/v1.21.1/...`.
- `terraform-provider-mgc` clone em `d20a7d5` (tag `v0.56.0`, 2026-10-06), que depende de `mgc-sdk-go v1.21.1` (`go.mod:6`).
- OpenAPI publicada no portal: `https://docs.magalu.cloud/api/virtual-machines` é renderizada pelo redocusaurus a partir de `./src/apis/vm.openapi.json` (spec id `vm-openapi`, info.version `v1`). O JSON foi extraído do chunk `https://docs.magalu.cloud/assets/js/1358fa80.4623c501.js`. A rede vem de `https://docs.magalu.cloud/assets/js/0c833796.92fa3a04.js` ("VPC API Product 1.156.0").
- OpenAPI do repositório da CLI: `https://github.com/MagaluCloud/magalu/blob/main/mgc/sdk/openapi/openapis/virtual-machine.openapi.yaml` (último commit no arquivo: `d609003`, 2026-10-15), `.../network.openapi.yaml` e `.../tag.openapi.yaml`.

**Aviso geral:** as duas OpenAPIs da Magalu não batem entre si. A do portal é mais antiga: não tem `labels`, `subnets` nem `init-logs`. A da CLI tem esses três. Nenhuma das duas tem `network_profile`, que só aparece no SDK. Onde as fontes divergem, as fichas abaixo mostram as duas versões.

---

QST-011 (a) — `Network` × `NetworkProfile`
Resposta: os dois campos do SDK aceitam VPC, sub-rede, SGs e IPv4 público on/off. Só `Network` (JSON `network`) está nas duas OpenAPIs e é o que o provider Terraform usa. `NetworkProfile` (JSON `network_profile`, para várias interfaces) existe só no SDK.
Evidência:
- `mgc-sdk-go@24886e5 compute/instances.go:85-86` · `Network *CreateParametersNetwork \`json:"network,omitempty"\`` / `NetworkProfile *CreateParametersNetworkProfile \`json:"network_profile,omitempty"\`` · 2026-10-24
- `compute/instances.go:111-114` · "CreateParametersNetworkProfile represents the configuration for attaching multiple network interfaces (VNICs) to an instance at creation time. It is mutually exclusive with the singular Network field." · 2026-10-24
- `cmd/examples/compute/main.go:224-225` · "NetworkProfile replaces the singular Network field when you need more than one interface. Do not set both at the same time." · 2026-10-24
- `terraform-provider-mgc@d20a7d5 mgc/virtualmachines/resource_instances.go:440-457` e `:487-496` · `createNetwork := computeSdk.CreateParametersNetwork{ AssociatePublicIp: ..., Interface: &computeSdk.CreateParametersNetworkInterface{...} }` … `Network: &createNetwork,` · 2026-10-24
- CLI `virtual-machine.openapi.yaml:3001-3060` (schema `InstanceCreateRequestV1Default`): as propriedades são `name, machine_type, ssh_key_name, image, availability_zone, network, user_data, labels, volumes`. Não existe `network_profile` · 2026-10-24
- Portal `vm.openapi.json`, schema `InstanceCreateRequestV1Default`: as propriedades são `name, machine_type, ssh_key_name, image, availability_zone, network, user_data`. Não existe `network_profile`, `labels` nem `subnets` · 2026-10-24
- `mgc-sdk-go v1.21.1 compute/instances.go:86` · `NetworkProfile` já existe no release estável · 2026-10-24
Inferência: como `network_profile` não aparece em nenhuma OpenAPI pública, nada público confirma que a API em produção o aceite. `network` é o caminho documentado e o que o Terraform exercita.
Impacto na spec: REQ-004 (fixar `Network`), 4.3 (`vpc_id`, `subnet_id`, `security_group_ids`, `associate_public_ip`), 4.5.

QST-011 (b) — Campos exatos de `CreateRequest`
Resposta: os campos e nomes JSON estão na tabela abaixo (SDK `v1.21.1` e `v1.22.0-beta.1` são iguais nestas structs).

| Item | Campo Go no SDK | JSON |
|---|---|---|
| VPC | `Network.Vpc *IDOrName` | `network.vpc.id` ou `network.vpc.name` |
| Sub-rede | `Network.Interface.Subnets *[]CreateParametersNetworkInterfaceWithID` | `network.interface.subnets[].id` |
| Security groups | `Network.Interface.SecurityGroups *[]CreateParametersNetworkInterfaceWithID` | `network.interface.security_groups[].id` |
| Interface já existente | `Network.Interface.ID *string` | `network.interface.id` |
| IPv4 público | `Network.AssociatePublicIp *bool` | `network.associate_public_ip` |
| Zona | `AvailabilityZone *string` | `availability_zone` |
| Imagem | `Image IDOrName` (`ID *string` ou `Name *string`) | `image.id` ou `image.name` |
| Tipo de máquina | `MachineType IDOrName` | `machine_type.id` ou `machine_type.name` |
| Chave SSH | `SshKeyName *string` | `ssh_key_name` |
| Labels | `Labels *[]string` | `labels` (lista de strings, não pares chave/valor) |
| User data | `UserData *string` | `user_data` |
| Nome | `Name string` | `name` |
| Snapshot | não existe em `CreateRequest`; ver FACT-B1 | — |

Evidência:
- `mgc-sdk-go@24886e5 compute/instances.go:79-89` (CreateRequest), `:92-96` (CreateParametersNetwork), `:99-103` (CreateParametersNetworkInterface), `:107-109` (`ID string \`json:"id"\``), `:142-145` (IDOrName `json:"id,omitempty,omitzero"` / `json:"name,omitempty,omitzero"`) · 2026-10-24
- CLI `virtual-machine.openapi.yaml:519-525` · "If both are specified, the interface id will take priority. You can either specify an image id or an image name. If you specify both, the image id will be used. … You can either specify a VPC id or a VPC name. If you specify both, the VPC id will be used." · 2026-10-24
- CLI `virtual-machine.openapi.yaml:3040-3045` · `labels: anyOf: - type: array items: type: string` · 2026-10-24
- Portal `vm.openapi.json` `SecurityGroups` / `InstanceCreateRequestV1NetworkDefault.interface`: `anyOf [ID, SecurityGroups, null]`. Essa versão não tem `subnets` · 2026-10-24
Inferência: o SDK serializa `AssociatePublicIp` como `*bool` com `omitempty`. Um ponteiro para `false` é enviado como `false`; só `nil` é omitido. O tipo é da linguagem Go, não está escrito na fonte. O exemplo do SDK usa `Image: {Name: "cloud-ubuntu-24.04 LTS"}` e `MachineType: {Name: "BV1-1-40"}` (`cmd/examples/compute/main.go:174-180`), e o Terraform só envia por nome (`resource_instances.go:486-491`).
Impacto na spec: REQ-004, 4.3 (`image` por nome é aceito; o envio por ID também, o que pode ser útil para imagem customizada), REQ-003 (`labels` é `[]string`: a "label do grupo" tem que ser uma string, por exemplo `fleeting-group=<nome>`, e não um par chave/valor).

QST-011 (c) — Encoding de `user_data`
Resposta: base64. O SDK envia a string sem codificar (não codifica nada sozinho), então o plugin tem que fazer `base64.StdEncoding` antes de preencher `UserData`.
Evidência:
- CLI `virtual-machine.openapi.yaml:525-526` (descrição de `POST /v1/instances`) · "The user data must be a Base64 encoded string." · 2026-10-24
- `mgc-sdk-go@24886e5 compute/instances.go:88` · `UserData *string \`json:"user_data,omitempty"\``. O pacote `compute` não usa base64 em nenhum ponto (grep sem ocorrência fora de `cmd/examples`) · 2026-10-24
- `cmd/examples/compute/main.go:171,185` · `base64UserData := base64.StdEncoding.EncodeToString([]byte(userData))` … `UserData: helpers.StrPtr(base64UserData),` · 2026-10-24
- `terraform-provider-mgc@d20a7d5 mgc/virtualmachines/resource_instances.go:249-256` · `Description: "User data for instance initialization (encoded in base64)."` … regex `^[A-Za-z0-9+/]*={0,2}$`, "The user data must be encoded in base64. You can use Terraform's builtin base64encode() for that." · 2026-10-24
- Portal `vm.openapi.json` e CLI `:3033-3038`: `user_data` é `type: string, maxLength: 65000, minLength: 1`, sem `format`. O único sinal é o exemplo `"user_data": "some_base64_script"` · 2026-10-24
Inferência: o limite de 65000 caracteres vale para a string já em base64, o que dá cerca de 48 KB de cloud-init cru. A fonte não diz isso; é cálculo.
Impacto na spec: REQ-004 (o plugin lê `user_data_file` e codifica em base64), 4.3 (`user_data_file`: documentar o limite), SEC-002 (o valor em base64 também não pode ir para o log).

---

QST-004 — Nomes dos escopos/produtos da API key
Resposta: nenhuma página pública lista os nomes que o console do ID Magalu mostra. As fontes públicas dão os nomes técnicos de escopo: `virtual-machine.read`, `virtual-machine.write`, `network.read`, `network.write`, `tags:tags-tr` e `tags:tags-tw`. A documentação traz um único rótulo de exemplo: "Virtual Machine [Read]".
Evidência:
- https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key · Console: "Selecione as aplicações da Magalu Cloud que deseja dar permissão"; CLI: "Select scopes: > Virtual Machine [ Read ]" · 2026-10-24
- CLI `virtual-machine.openapi.yaml`: há 11 operações com `OAuth2: - virtual-machine.read` (por exemplo, list em `:500-501` e `init-logs` em `:1136-1137`) e 18 com `virtual-machine.write` (por exemplo, `POST /v1/instances` em `:625-626`) · 2026-10-24
- CLI `network.openapi.yaml:348-350,364-366` (`GET /v0/public_ips`) · `OAuth2: - network.read` … `x-permission: permission-name: net_fip_list product-name: network`. No arquivo há 22 `network.read` e 28 `network.write` · 2026-10-24
- CLI `tag.openapi.yaml:765-767` (attach) · `OAuth2: - tags:tags-tw`. A leitura usa `tags:tags-tr` (`:44-46`) · 2026-10-24
- `github.com/MagaluCloud/magalu mgc/sdk/static/auth/api_key/create.go:23,99-105` · `const scopesURL = "https://api.magalu.cloud/iam/api/v1/scopes"` … `if company.Name == "Magalu Cloud" { … scopeName := product.Name + " [" + scope.Name + "]" + " - " + scope.Title` · 2026-10-24
Inferência: o catálogo de escopos é dinâmico. A CLI o busca em tempo de execução num endpoint autenticado e monta o rótulo como "Produto [escopo] - título". Os nomes de console ("Virtual Machine", "Network"?) não estão em fonte pública. Os escopos que o plugin precisaria, deduzidos das OpenAPIs, são: `virtual-machine.read`, `virtual-machine.write` e `network.read` (para listar IPs públicos e portas); `tags:tags-tw` só se REQ-014 for implementado. Não se sabe se `POST /v1/instances` com `associate_public_ip=true` ou `DELETE ...?delete_public_ip=true` também exige `network.write` na key.
Para fechar: (1) Danilo abre ID Magalu > API Keys > Criar API Key e anota (ou fotografa) a lista de produtos e escopos sem concluir a criação; ou (2) com autorização, um `GET https://api.magalu.cloud/iam/api/v1/scopes` autenticado. Para a dúvida sobre `network.write`: criar uma VM com IP público usando uma key sem `network.write` (M2, gasto real).
Impacto na spec: QST-004 continua aberta na forma "nome no console"; REQ-002, SEC-004, DOC-001 (tabela de produtos necessários), CON-005.

QST-005 — Tags de faturamento na criação
Resposta: não dá para associar na criação. A requisição de criação de VM não tem campo de tag (só `labels`). Tags FinOps são associadas depois, pela API de Tags (`POST /v0/resources/{external_id}/tags`), que é API pública, não só console, e o SDK expõe como `tag.Resources().AttachTags`.
Evidência:
- CLI `virtual-machine.openapi.yaml:3001-3060`: as propriedades de `InstanceCreateRequestV1Default` são `name, machine_type, ssh_key_name, image, availability_zone, network, user_data, labels, volumes`, sem `tags` · 2026-10-24
- https://docs.magalu.cloud/docs/finops/bss/tags/attach-tags · "Após criar a estrutura de Tags com Key e Values, associe as Tags aos recursos na sua infraestrutura. mgc tag resources attach --external-id="<id-do-recurso>" --tags='[ { "name":"environment", "value":"prod" } ]'" · 2026-10-24
- CLI `tag.openapi.yaml:757-806` · `/v0/resources/{external_id}/tags: post: summary: Attach tags to a resource` … "external_id … External ID of the resource, as used by its own product" … "Both the tag and the value must already exist." · 2026-10-24
- `mgc-sdk-go@24886e5 tag/resources.go:82` · `AttachTags(ctx context.Context, externalID string, req AttachTagsRequest) (*Resource, error)`; `tag/client.go:52` usa `baseURL: client.Global` (`https://api.magalu.cloud`) e `DefaultBasePath = "/tags"` · 2026-10-24
- https://docs.magalu.cloud/docs/finops/bss/tags/tags-overview · "Atualmente, o recurso de Tags está disponível apenas para o produto de Virtual Machines." · 2026-10-24
- Fonte divergente: `terraform-provider-mgc mgc/tags/resource_tag_attachment.go:72` · "ID of the resource to tag, such as a VPC or cluster ID." · 2026-10-24
Inferência: o `external_id` de uma VM deve ser o UUID da instância, mas nenhuma fonte diz isso explicitamente; `tag.ResourceTypes().List` lista os tipos que aceitam tag. Não se sabe se a API aceita a associação enquanto a VM ainda está sendo criada. A tag e o valor precisam existir antes, então o plugin teria que exigir que o operador os crie, ou criá-los ele mesmo com escopo de escrita de tags. O delete da VM não diz o que acontece com a associação.
Para fechar: uma chamada real, com autorização: criar VM, chamar `AttachTags(<uuid da VM>, …)` logo após o `201`, e ver se o recurso aparece em `GET /v0/resources/{uuid}`.
Impacto na spec: REQ-014 (vira passo pós-criação, opcional, com escopo `tags:tags-tw`), REQ-004 (falha ao associar tag não pode desfazer a criação; ver REL-004), 4.3 (nova chave, por exemplo `billing_tags`), 4.5 (nova API Tags), QST-004.

---

FACT-B1 — Criação a partir de snapshot
Resposta: é outro endpoint, `POST /v1/snapshots/{id}` ("Restore a snapshot to an instance"), com outro corpo (`RestoreSnapshotRequest`), e esse corpo não tem `labels` nem `image`. Responde `202` com `{"id"}`.
Evidência:
- `mgc-sdk-go@24886e5 compute/snapshots.go:60-67` · `type RestoreSnapshotRequest struct { Name string; MachineType IDOrName; SSHKeyName *string; AvailabilityZone *string; Network *CreateParametersNetwork; UserData *string }`; o mesmo em `v1.21.1 compute/snapshots.go:59-66` · 2026-10-24
- `compute/snapshots.go:272-279` · `func (s *snapshotService) Restore(ctx, callOpts, id string, restoreReq RestoreSnapshotRequest) (string, error)` … `fmt.Sprintf("/v1/snapshots/%s", id)` · 2026-10-24
- CLI `virtual-machine.openapi.yaml:4955-5000` (`SnapshotRestoreRequestV1Default`): as propriedades são `name, machine_type, ssh_key_name, availability_zone, network, user_data`, sem `labels`. O portal `vm.openapi.json` traz o mesmo schema e a resposta `"202": CreateResponse` · 2026-10-24
- `terraform-provider-mgc resource_instances.go:462-472` · `if state.SnapshotID.ValueString() != "" { createdID, err = r.vmSnapshots.Restore(ctx, state.SnapshotID.ValueString(), computeSdk.RestoreSnapshotRequest{…})` · 2026-10-24
- `mgc-sdk-go compute/instances.go:210-225` (`InstanceService`): não há método para alterar labels de uma instância existente (há só Rename, Retype, Start, Stop, Suspend, Attach/DetachNetworkInterface, InitLog) · 2026-10-24
Inferência: uma VM criada a partir de snapshot sai sem label, e não há API pública documentada para pôr a label depois. Pela regra atual de REQ-003 (nome + label), o plugin não enxergaria essas VMs. O caminho por imagem customizada (`/v1/images/custom` existe na OpenAPI da CLI, `virtual-machine.openapi.yaml:80`) com `CreateRequest.Image.ID` manteria `labels`; isso não foi testado.
Impacto na spec: REQ-003 × REQ-004 / 4.3 `snapshot_id` estão em conflito. O Lead decide entre tirar `snapshot_id` da v1, aceitar só o nome como marca para VMs de snapshot, ou trocar por imagem customizada. Também afeta GUD-002 e 4.5.

FACT-B2 — Autenticação no mgc-sdk-go
Resposta: a API key vai no header `X-API-Key` (ou `Authorization: Bearer <jwt>` com `WithJWToken`). O SDK não lê nenhuma variável de ambiente: a key entra por `client.WithAPIKey(key)`. O nome `MGC_API_TOKEN` só aparece nos exemplos.
Evidência:
- `mgc-sdk-go@24886e5 internal/http/client.go:73-78` · `if c.JWToken != "" { req.Header.Set("Authorization", c.JWToken) } if c.APIKey != "" { req.Header.Set("X-API-Key", c.APIKey) }` · 2026-10-24
- `client/config.go:36-38` · "WithAPIKey sets the API key for authentication. This option is required for all API operations." · 2026-10-24
- `client/call_options.go:5` · `const ProjectIDHeader = "X-Project-Id"` (opcional, por chamada) · 2026-10-24
- grep `Getenv` em todo o SDK fora de `cmd/` e testes: nenhuma ocorrência. `cmd/examples/compute/main.go:76` (e `:162`) · `apiToken := os.Getenv("MGC_API_TOKEN")` · 2026-10-24
- `internal/http/client.go:69-71` loga `"apiKey", "redacted"` em debug; `:140-143` loga `"making request"` com `method` e `url` em nível Info a cada tentativa · 2026-10-24
Inferência: o nome da variável de ambiente do plugin é escolha livre da spec. Não há convenção imposta pelo SDK. O Terraform também não lê variável de ambiente (grep `Getenv` em `mgc/` sem ocorrência). O SDK usa `slog.Default()` se nenhum logger for passado, então o plugin deveria injetar o seu com `client.WithLogger`.
Impacto na spec: SEC-001, 4.3 (`api_key` e o nome da variável de ambiente ficam a definir pelo Lead), REQ-002.

FACT-B3 — Região e base URL
Resposta: a região se escolhe com `client.WithBaseURL(client.BrSe1 | client.BrNe1)`. O padrão é `BrSe1`. O serviço acrescenta `/compute`, `/network` ou `/tags`. O host do NE1 diverge entre as fontes.
Evidência:
- `mgc-sdk-go@24886e5 client/regions.go:10-16` · `BrNe1 MgcUrl = "https://api.magalu.cloud/br-ne1"`, `BrSe1 MgcUrl = "https://api.magalu.cloud/br-se1"`, `BrMgl1 MgcUrl = "https://api.magalu.cloud/br-se-1"`, `Global MgcUrl = "https://api.magalu.cloud"` · 2026-10-24
- `client/client.go:40` · `BaseURL: BrSe1,`; `compute/client.go:14` · `DefaultBasePath = "/compute"`; `network/client.go:14` · `DefaultBasePath = "/network"` · 2026-10-24
- CLI `virtual-machine.openapi.yaml:5054-5066` · `url: https://{env}/{region}/compute` … `enum: - br-ne1 - br-se1` · 2026-10-24
- Divergente: portal `vm.openapi.json` `servers` · `"https://api.magalu.cloud/br-ne-1/compute/" "Server for NE1"` (com hífen extra) · 2026-10-24
- `terraform-provider-mgc mgc/utils/regions.go:20-22` · `"br-ne1": client.BrNe1.String()`, `"br-se1": client.BrSe1.String()` · 2026-10-24
Inferência: SDK, CLI e Terraform concordam em `br-ne1`. O `br-ne-1` do portal parece erro de documentação, mas não foi testado.
Impacto na spec: REQ-012, 4.3 `region` (mapear `br-se1` / `br-ne1` para as constantes do SDK).

FACT-B4 — Versão de Go e tags do SDK
Resposta: o `go.mod` do SDK declara `go 1.25.3`, tanto em `v1.21.1` quanto em `v1.22.0-beta.1`. Isso é compatível com Go 1.26.0 (CMP-001), então não há conflito. O último release estável é `v1.21.1` (2026-10-06). A tag mais recente é `v1.22.0-beta.1` (HEAD, 2026-10-16), que muda as assinaturas (`callOpts client.CallOptions` em todos os métodos de compute).
Evidência:
- `mgc-sdk-go@24886e5 go.mod:3` · `go 1.25.3`; `v1.21.1 go.mod:3` · `go 1.25.3` · 2026-10-24
- `git ls-remote --tags https://github.com/MagaluCloud/mgc-sdk-go` · `… v1.21.0, v1.21.1, v1.22.0-beta.1` · 2026-10-24
- `https://api.github.com/repos/MagaluCloud/mgc-sdk-go/releases` · `"tag_name": "v1.21.1", "prerelease": false, "published_at": "2026-10-06T12:06:45Z"` (`v1.22.0-beta.1` não tem release) · 2026-10-24
- `v1.21.1 compute/instances.go:213` · `Create(ctx context.Context, req CreateRequest) (string, error)` × `24886e5 compute/instances.go:213` · `Create(ctx context.Context, callOpts client.CallOptions, req CreateRequest) (string, error)` · 2026-10-24
- Dependência direta `github.com/minio/minio-go/v7 v7.0.95` → `go.mod` dela: `go 1.23.0` (`https://raw.githubusercontent.com/minio/minio-go/v7.0.95/go.mod`) · 2026-10-24
Inferência: as dependências indiretas `golang.org/x/{crypto v0.45.0, net v0.47.0, sys v0.38.0, text v0.31.0}` não foram verificadas uma a uma. Pela época, devem exigir Go 1.24 ou menos. O `go.mod` do terraform-provider-mgc exige `go 1.26.3`, mas isso não afeta o plugin, que não depende dele.
Impacto na spec: CMP-001 (sem conflito), novo registro em 7.2 para fixar `mgc-sdk-go v1.21.1` (estável) e evitar a quebra de API do beta. As assinaturas citadas nesta ficha de SDK (com `callOpts`) são as do beta.

FACT-B5 — IPs públicos: listagem, labels e vínculo com a VM
Resposta: dá para listar todos os IPs públicos do tenant com `GET /v0/public_ips` (SDK `network.PublicIPs().List`, sem paginação nem filtro). O IP público não tem labels. Os campos são `id, external_id, vpc_id, tenant_id, project_type, description, public_ip, port_id, created_at, updated, status, error`. O único vínculo com uma VM é `port_id`, que é o ID da interface de rede da instância (`instance.network.interfaces[].id`).
Evidência:
- `mgc-sdk-go@24886e5 network/public_ips.go:14-27` (struct `PublicIPResponse`, sem labels) e `:50-57` · `"/v0/public_ips"` · 2026-10-24
- CLI `network.openapi.yaml:341-367` · `summary: Tenant's public IP list` … `security: OAuth2: network.read`, sem parâmetros de query; `:4556-4622` schema `PublicIpDb`, sem labels. O portal `net.openapi.json` traz o mesmo `PublicIpDb` (grep "label" sem ocorrência) · 2026-10-24
- `terraform-provider-mgc resource_instances.go:665-676` · `if ni.Primary != nil && *ni.Primary { primaryPortID = ni.ID … port, err := r.networkPorts.Get(ctx, primaryPortID)`, ou seja, o ID da interface da instância é usado como ID de porta da rede · 2026-10-24
- `mgc-sdk-go compute/instances.go:188-195` · `NetworkInterface { ID; …; AssociatedPublicIpv4 *string \`json:"associated_public_ipv4,omitempty"\` }` · 2026-10-24
- `network/vpcs.go:88-90` · `PublicIPCreateRequest struct { Description *string \`json:"description,omitempty"\` }` (criação avulsa em `POST /v0/vpcs/{vpc_id}/public_ips`) · 2026-10-24
Inferência: "IP com a label do grupo e sem VM" (CST-003) não é implementável como está escrito. Um IP solto (`port_id` vazio) cujo VM já foi apagada não carrega nada que o ligue ao grupo. Não se sabe qual `description` a Magalu põe no IP criado via `associate_public_ip`. Alternativas, nenhuma testada: (1) logar todo IP com `port_id` vazio no tenant (sem filtro de grupo); (2) o plugin criar o IP ele mesmo com `description` = marca do grupo e anexá-lo à porta, em vez de `associate_public_ip`.
Para fechar: com autorização, um `GET /v0/public_ips` numa conta com uma VM criada com `associate_public_ip=true`, para ver `description` e `external_id`.
Impacto na spec: CST-003 (reescrever o critério), REQ-005, 4.5 (linha "Rede").

FACT-B6 — Resposta da criação (assíncrona)
Resposta: `POST /v1/instances` responde `201` com `{"id": "<uuid>"}` na hora. A VM fica pronta depois, quando chega ao estado `running`. O restore de snapshot responde `202` com o mesmo corpo.
Evidência:
- CLI `virtual-machine.openapi.yaml:535-541` · `'201': description: Successful Response … $ref: '#/components/schemas/CreateResponse'`; `:2592` `CreateResponse` (`id: string`, required). Portal: exemplo de resposta `{"id": "9ec75090-2872-4f51-8111-53d05d96d2c6"}` · 2026-10-24
- Portal e CLI, descrição de create · "An instance is ready for you to use when it's in the running state." · 2026-10-24
- `mgc-sdk-go@24886e5 compute/instances.go:333-346` · `ExecuteSimpleRequestWithRespBody[struct{ ID string }](… http.MethodPost, "/v1/instances", createReq …) … return res.ID, nil` · 2026-10-24
- `terraform-provider-mgc resource_instances.go:505` · `r.waitUntilInstanceStatusMatches(ctx, createdID, StatusCompleted)` (polling depois da criação) · 2026-10-24
Inferência: nenhuma.
Impacto na spec: REQ-004 (`Increase` conta como aceita no `201`), REQ-009, REQ-015 (o UUID já existe no retorno).

FACT-B7 — `associate_public_ip` é `true` por padrão na API
Resposta: se `network` for omitido, ou se `associate_public_ip` não for enviado, a API cria IPv4 público.
Evidência:
- Portal `vm.openapi.json` `InstanceCreateRequestV1Default.network` · `"default": {"vpc": {"name": "default"}, "associate_public_ip": true}` · 2026-10-24
- CLI `virtual-machine.openapi.yaml:3102-3105` · `associate_public_ip: type: boolean … default: true`; `:3094` VPC padrão `name: vpc_default` (o portal diz `"default"`, outra divergência) · 2026-10-24
Inferência: para cumprir "padrão: falso" de 4.3, o plugin precisa sempre enviar `Network` com `AssociatePublicIp: &false`.
Impacto na spec: 4.3 `associate_public_ip`, CST-002.

FACT-B8 — O SDK repete POST de criação
Resposta: o cliente HTTP do SDK repete qualquer método, inclusive `POST /v1/instances`, em erro de rede, 5xx e 429, até 3 tentativas por padrão.
Evidência:
- `mgc-sdk-go@24886e5 internal/retry/retry.go:9` · `return statusCode >= 500 || statusCode == 429` · 2026-10-24
- `internal/http/client.go:123-171` · `for attempt := range c.RetryConfig.MaxAttempts { … resp, err := c.HTTPClient.Do(clonedReq); if err != nil { lastError = err; continue } … if !retry.ShouldRetry(resp.StatusCode) { return nil, lastError } continue }` · 2026-10-24
- `client/client.go:15` · `DefaultMaxAttempts = 3`; `client/config.go:98` · `WithRetryConfig(maxAttempts int, …)` · 2026-10-24
Inferência: um timeout ou 5xx depois de a Magalu já ter aceitado o POST pode gerar VM duplicada, o que viola REL-002. O SDK não envia chave de idempotência.
Impacto na spec: REL-001, REL-002 (decidir `WithRetryConfig(1, …)` para criação, ou reconciliar por nome depois de erro).

FACT-B9 — Labels podem exigir `expand=labels` na listagem
Resposta: a OpenAPI da CLI lista `labels` como valor de `expand` em `GET /v1/instances` e `GET /v1/instances/{id}`. O SDK não tem constante para esse valor.
Evidência:
- CLI `virtual-machine.openapi.yaml:435-447` · `name: expand … 'You can get more detailed info about: [''image'', ''machine-type'', ''machine-types'', ''network'', ''labels'']'` · 2026-10-24
- `mgc-sdk-go@24886e5 compute/instances.go:20-24` · só `InstanceImageExpand = "image"`, `InstanceMachineTypeExpand = "machine-type"`, `InstanceNetworkExpand = "network"`. Mas `Instance.Labels *[]string \`json:"labels"\`` existe (`:68`) · 2026-10-24
- CLI `:448-458` · header `x-api-version` obrigatório, default `'1.1'`; o SDK manda `VmInstanceHeaderVersion = "1.1"` em List e Get (`instances.go:28-29,260,361`) · 2026-10-24
Inferência: se `labels` só vier com expand, o plugin precisa passar `compute.InstanceExpand("labels")`, o que o tipo string permite. Isso não foi testado.
Para fechar: uma chamada real de listagem com e sem `expand=labels`.
Impacto na spec: REQ-003, REQ-006, CON-004.
