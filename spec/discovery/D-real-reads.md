# Discovery D: leituras reais autorizadas (QST-004, QST-002, D-025/D-027, QST-001, QST-003, D-023/FACT-B5)

Data de todas as chamadas: 2026-10-24. Autorização de Danilo (2026-10-24): só leitura do catálogo de escopos, de instâncias de VM e de IPs públicos. Só foram feitas requisições HTTP `GET` (lista no fim).

Contexto da amostra (só estrutura, SEC-007):
- Autenticação: o `Bearer` do login OAuth da CLI `mgc` v0.48.0, obtido com `mgc auth access-token`. Não foi usada API key. Toda chamada de compute levou `x-api-version: 1.1`.
- Inventário do tenant: `br-se1` tem 1 VM e 1 IP público, ligado a essa VM. `br-ne1` tem 0 VMs e 0 IPs públicos.
- Limites da amostra: com uma VM só, não há como ver ordenação nem paginação. Essa VM também não tem nenhuma label. Os pontos que dependem disso aparecem como **não fechados**.
- Nenhum UUID, nome, IP ou label do tenant aparece abaixo. Os exemplos usam placeholders.

---

```
QST-004
Resposta: Não fechada pela chamada: o catálogo `GET /iam/api/v1/scopes` recusou o login da CLI com 403, então os rótulos que o console mostra continuam sem fonte. O token da CLI confirma os identificadores técnicos `virtual-machine.read`, `virtual-machine.write`, `network.read` e `network.write`, sem escopo próprio para IP público.
Evidência:
  (a) curl -s -H "Authorization: Bearer <token>" https://api.magalu.cloud/iam/api/v1/scopes · HTTP 403, corpo {"origin":"iam-api","product":"turiaiam","message":"The user is not accessing using their corporate login"} · 2026-10-24
  (b) A mesma URL respondeu duas vezes 401 {"detail":"Invalid authentication credentials"} antes disso. A causa foi do Discovery: o header ia com o prefixo de formatação da saída de `mgc auth access-token --raw` (`<chave>: <jwt>`). Corrigido o header, a resposta passou a ser 403 (a) · 2026-10-24
  (c) Decodificação local, sem rede, do claim `scope` do JWT da CLI · 36 escopos. Os que casam com virtual-machine|network|tag|block|pa: são block-storage.read, block-storage.write, network.read, network.write, virtual-machine.read, virtual-machine.write e pa:{accounts-business:update, accounts:read, api-products:read-all, clients:read, cloud-cli:features, delegations:delete, delegations:read, delegations:write, sa:manage, scopes-approval:read, scopes:read, tenants:read, whoami:read}. Nenhum escopo `tags:*`. Nenhum escopo específico de IP público ou floating IP · 2026-10-24
  (d) Fonte da CLI, MagaluCloud/magalu@e072245 mgc/sdk/static/auth/api_key/create.go:23 e :79-106 · `const scopesURL = "https://api.magalu.cloud/iam/api/v1/scopes"` é o único endpoint de catálogo da CLI, e o rótulo é montado como `product.Name + " [" + scope.Name + "]" + " - " + scope.Title`, só para `company.Name == "Magalu Cloud"` · 2026-10-24
  (e) mgc/sdk/static/auth/login.go:99-116 · no login a CLI pede `BuiltInScopes()` mais `mgcAuthScope.ListAllAvailable(ctx)` (escopos de todas as OpenAPIs embutidas) mais "evt:event-tr" e "pa:sa:manage". O binário local v0.48.0 não tem o comando `mgc tag` (`mgc tag --help` falha) · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: o 403 indica que o IAM só entrega o catálogo a um login feito em contexto de conta corporativa (empresa/organização). O token da CLI tem `pa:scopes:read` e `pa:cloud-cli:features`, então a recusa não parece ser falta de escopo. Não confirmado.
  - INFERÊNCIA: a falta de `tags:*` no token vem da v0.48.0 local não embutir a OpenAPI de tags, e não prova que o escopo não exista. As fontes públicas (ficha B) já dão `tags:tags-tr` e `tags:tags-tw`.
  - INFERÊNCIA: como o token tem todos os escopos das OpenAPIs embutidas e nenhum é de IP público, as operações de IP público usam `network.read` e `network.write` (o que bate com `network.openapi.yaml`, ficha B). O catálogo do console pode ainda assim mostrar outra granularidade.
  - Os rótulos legíveis ("Produto [escopo] - título") seguem sem evidência. Para fechar: Danilo abre ID Magalu > API Keys > Criar e anota os rótulos de Virtual Machine, Network e Tags, ou repete (a) logado num contexto corporativo.
Impacto na spec: QST-004 continua parcial (D-033). REQ-002, SEC-004 e DOC-001 podem citar os quatro identificadores técnicos como confirmados em token real. Os rótulos de console continuam pendentes.
```

```
QST-002
Resposta: O filtro `name` de `GET /v1/instances` é substring sem diferenciar maiúsculas de minúsculas. Os caracteres `_` e `%` da consulta funcionam como curingas, igual a um `ILIKE '%<valor>%'`.
Evidência: GET https://api.magalu.cloud/br-se1/compute/v1/instances?_limit=1000&name=<v> · com N = o nome de uma VM existente (14 caracteres, todo minúsculo, nunca anotado), `meta.page.total` deu: name=N → 1; name=<primeira metade de N> → 1; name=<miolo de N, que não é prefixo> → 1; name=<N em maiúsculas> → 1; name=<miolo com caixa alternada> → 1; controle negativo name=<string ausente de N> → 0; name=<1º + último caractere de N, não contíguos> → 0; name=<miolo com 1 caractere trocado por "_"> → 1; name=<miolo com 1 caractere trocado por "%"> → 1; name= (vazio) → 1 (o mesmo que sem filtro). O tenant tem 1 VM na região · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: o `_` e o `%` não escapados sugerem `LIKE`/`ILIKE` no backend. Com uma VM só não dá para separar "curinga" de "filtro ignorado nesse caso", mas os dois controles negativos mostram que o filtro é aplicado.
  - INFERÊNCIA: como é substring, `name=<grupo>-` traz um superconjunto do grupo, incluindo `ci-arm-…` quando o grupo é `ci` e qualquer VM com `<grupo>-` no meio do nome. Pode servir de pré-filtro, desde que o plugin mantenha o casamento exato `^<name>-[0-9a-f]{8}$` mais a label no cliente (D-027). O regex de D-027 não aceita `_` nem `%`, então o nome do grupo nunca carrega curinga.
  - Ordenação, paginação com mais de uma página e nomes com acento não foram testados.
Impacto na spec: D-025 (a premissa "se for exato, filtrar por prefixo esconderia as VMs" cai, e o Lead decide se passa a usar `?name=<name>-` como pré-filtro), REQ-006, CON-004, 4.5 linha "Listar instâncias". O fake precisa modelar substring sem caixa (e opcionalmente `_`/`%` como curinga).
```

```
D-025 / D-027 (labels e expand)
Resposta: `labels` só vem com `expand=labels`. Sem esse expand a chave nem aparece (não vem `null`). Com o expand, vem como array de strings, e a VM sem label recebe `[]`. `expand` aceita vários valores tanto repetindo o parâmetro quanto separando por vírgula.
Evidência:
  (a) GET …/br-se1/compute/v1/instances?_limit=1000 · as chaves de cada instância são availability_zone, created_at, id, image{id}, machine_type{id}, name, network{interfaces[{id}]}, ssh_key_name, state, status, updated_at. Não aparecem labels, error nem user_data · 2026-10-24
  (b) GET …/instances?_limit=1000&expand=labels · as mesmas chaves e mais `labels`, com valor `[]` · 2026-10-24
  (c) GET …/instances?_limit=1000&expand=labels&expand=network (parâmetro repetido) · HTTP 200, vêm `labels` e a rede expandida · 2026-10-24
  (d) GET …/instances?_limit=1000&expand=labels,network (vírgula, formato do mgc-sdk-go) · HTTP 200, resultado igual ao de (c) · 2026-10-24
  (e) GET …/instances/<uuid> sem expand · nada de `labels`, rede só `{interfaces:[{id}]}`. GET …/instances/<uuid>?expand=labels · `labels: []`. GET …/instances/<uuid>?expand=labels&expand=network · `labels` mais a rede expandida · 2026-10-24
  (f) Forma da rede com expand=network: {vpc:{id,name}, interfaces:[{id, name, security_groups:[string], primary:bool, associated_public_ipv4:string, ip_addresses:{private_ipv4:string, public_ipv6:string}, mac_address:string}]}. O campo `mac_address` não está na lista da ficha A (FACT-A2) · 2026-10-24
  (g) Formato de label no tenant: nenhum a mostrar, porque a única VM tem `labels: []` · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: chaves nulas parecem omitidas, não enviadas como `null`. Faltam `error` e `user_data` numa VM sem erro, e o OAS as declara nullable. O decoder do plugin e o fake devem tratar chave ausente e `null` como equivalentes.
  - Continua aberto: se a API aceita labels com `:`, `=` ou `/`, e se `fleeting-group-<name>` volta igual ao que foi enviado. Fecha no M2 com uma criação real.
  - Timestamp da VM: `created_at` no formato `YYYY-MM-DDTHH:MM:SSZ` (RFC 3339, UTC, sem fração).
Impacto na spec: D-025 (o `expand=labels` é obrigatório, como já previsto; quando precisar de rede, pode ir junto em `expand=labels,network`), D-027, REQ-003, REQ-006, FACT-A2, FACT-B9 (fecha: o expand é necessário), fake client.
```

```
QST-001 (conferência com dados reais)
Resposta: O único par observado é `state=running` + `status=completed` (1 VM), e os dois literais estão nos enums do OpenAPI registrados na ficha A.
Evidência: GET https://api.magalu.cloud/{br-se1|br-ne1}/compute/v1/instances?_limit=1000 · br-se1 tem 1 instância (running, completed): state no enum = sim, status no enum = sim. br-ne1 tem 0 instâncias · 2026-10-24
Inferência (se houver): nenhuma. A amostra não cobre os outros literais nem as transições (criação, exclusão, `deleted`), que continuam para o M2 (ficha A, QST-001).
Impacto na spec: nenhum novo. A linha (6) de D-024 ganha confirmação real.
```

```
QST-003
Resposta: Nenhuma resposta, seja de compute, network ou IAM, trouxe header de limite de taxa (`X-RateLimit-*`, `RateLimit-*` ou `Retry-After`). Os únicos headers parecidos são identificadores de rastreio.
Evidência:
  (a) As 23 GETs de compute e network (br-se1 e br-ne1) só trouxeram estes headers: access-control-allow-origin, connection, content-length, content-type, date, x-mgc-trace-id, x-request-id · 2026-10-24
  (b) GET https://api.magalu.cloud/iam/api/v1/scopes (403) · headers: alt-svc, content-length, content-type, date, via · 2026-10-24
Inferência (se houver): INFERÊNCIA: o volume foi baixo (cerca de 25 GETs em poucos segundos) e nada provocou 429, então não se sabe se um 429 traria `Retry-After`. `x-request-id` e `x-mgc-trace-id` servem para correlacionar com o suporte, mas carregam valores únicos, que não devem ir para fixture.
Impacto na spec: QST-003 continua aberta para o suporte. D-026 se mantém. REL-001 pode registrar que não há header de limite em respostas 2xx. SEC-007: não pôr valores de `x-request-id`/`x-mgc-trace-id` em fixture.
```

```
D-023 / FACT-B5 (IPs públicos)
Resposta: O objeto de IP público tem os campos `id, external_id, vpc_id, tenant_id, project_type, description, public_ip, port_id, created_at, updated, status, error`. Para o IP ligado à VM, `port_id` vem preenchido e é igual ao `id` da interface primária. Nenhum outro campo cita a VM (nem nome nem ID).
Evidência:
  (a) GET https://api.magalu.cloud/br-se1/network/v0/public_ips · HTTP 200, corpo `{"public_ips":[…]}` com 1 item, sem `meta` nem paginação. br-ne1 → `{"public_ips":[]}` · 2026-10-24
  (b) Tipos observados no item ligado: id:string, external_id:null, vpc_id:string, tenant_id:string, project_type:string (valor "default"), description:string, public_ip:string, port_id:string, created_at:string, updated:string, status:string (valor "attached"), error:null · 2026-10-24
  (c) Os vínculos foram comparados localmente, sem imprimir valores. `port_id` = `network.interfaces[].id` da interface com `primary: true`: sim. `public_ip` = `associated_public_ipv4` dessa interface: sim. Algum campo do IP além de `port_id` contém o nome ou o UUID da VM: não · 2026-10-24
  (d) `description` segue o modelo `port_<uuid>_public_ip`. Esse UUID não é igual a nenhum valor do próprio IP (id, port_id, vpc_id, tenant_id) nem a nenhum campo da VM com `expand=network` · 2026-10-24
  (e) Formato de data do IP: `created_at` e `updated` como `YYYY-MM-DDTHH:MM:SS.ffffff`, sem fuso e com microssegundos, diferente do `…Z` da VM · 2026-10-24
Inferência (se houver):
  - INFERÊNCIA: o modelo `port_<uuid>_public_ip` parece gerado pela plataforma quando o IP nasce junto com uma porta, provavelmente via `associate_public_ip`. O UUID pode ser um ID interno ou o de uma porta anterior. Não confirmado, e a origem do IP no tenant não é conhecida.
  - Não deu para observar `port_id` nulo, porque o tenant não tem IP solto. O OAS (ficha B) é a única fonte de que ele pode ser vazio. O valor de `status` para IP solto e o formato de `port_id` quando vazio (`null` ou ausente) continuam desconhecidos.
  - `external_id` veio `null` neste IP, então não serve como vínculo.
Impacto na spec: D-023 se confirma (o único vínculo útil é `port_id` ↔ interface primária, mais o `public_ip` que `Decrease` registra). CST-003, REQ-005. O fake de IP público deve usar o fuso e os campos de (b) e (e).
```

---

## Comandos executados (auditoria)

Todos `GET` ou leitura local. Nenhum create, update, delete, start, stop, attach ou detach. Nenhum `api-key`, `tenant set` ou `logout`. O token foi capturado e usado dentro do mesmo comando e nunca impresso. Nenhum `--debug` nem `curl -v`.

Locais (sem rede, ou só ajuda/versão):
1. `mgc --version`; `mgc auth --help`; `mgc auth access-token --help`; `mgc virtual-machine instances list --help`; `mgc network public-ips list --help`; `mgc tag --help` (falhou: o comando não existe na v0.48.0).
2. `mgc auth access-token --raw`, só dentro de substituição de comando, sem `--validate`, para montar o header. Executado 7 vezes no total: 5 para montar o header de chamadas de rede e 2 para inspeção local (formato da saída e claim `scope`).
3. Inspeção local do formato da saída (tamanho, número de pontos) e decodificação local do claim `scope` do JWT, imprimindo só os nomes de escopo filtrados.

Rede (HTTP GET):
4. `GET https://api.magalu.cloud/iam/api/v1/scopes` ×3 (401, 401, 403).
5. `mgc virtual-machine instances list --region br-se1 -o json --raw` ×1 (GET /br-se1/compute/v1/instances).
6. Para `<reg>` ∈ {br-se1, br-ne1}: `GET /<reg>/compute/v1/instances` com `?_limit=1000`, `&expand=labels`, `&expand=labels&expand=network` e `&expand=labels,network` (8 GETs).
7. `GET /br-se1/compute/v1/instances?_limit=1000&name=<v>` com `<v>` ∈ {N, prefixo, miolo, MAIÚSCULAS} (4 GETs) e `GET /br-se1/compute/v1/instances?name=<v>` com `<v>` ∈ {ausente, não-contíguo, miolo com `_`, miolo com `%`, miolo com caixa alternada, vazio} (6 GETs).
8. `GET /br-se1/compute/v1/instances/<uuid>` sem expand, com `?expand=labels` e com `?expand=labels&expand=network` (3 GETs).
9. `GET /<reg>/network/v0/public_ips` para br-se1 e br-ne1 (2 GETs).

Total: 27 GETs (3 IAM, 1 pela CLI, 23 por script). Os headers usados foram `Authorization: Bearer <token>`, `x-api-version: 1.1` e `Accept: application/json`.

Observação: a CLI `mgc` renova o token OAuth sozinha quando ele expira (`mgc/core/auth/auth.go:241-262`, `mgc/core/http/refresh.go:52-79`). Essa renovação é uma troca de token com o ID Magalu e não altera nenhum recurso do tenant. O Discovery não chamou `--validate` e não sabe se houve renovação.

Os scripts estão em `<scratchpad>/discovery/{reads.py, reads2.py, analyze.py}` e só fazem `GET`. As respostas brutas (com dados do tenant) foram apagadas do scratchpad depois da análise.
