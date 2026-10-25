---
title: Prompt de time de agentes — fleeting plugin da Magalu Cloud para GitLab Runner
version: 0.2 (rascunho)
date_created: 2026-10-24
last_updated: 2026-10-25
owner: Danilo Dorgam (codeinloop) <danilo.dorgam@codeinloop.com.br>
reviewers: Moss (Orbyon) — revisão contra fontes em 2026-10-25
tags: [tool, gitlab-runner, fleeting, autoscaling, magalu-cloud, golang]
---

# Introdução

Este documento define os requisitos do `fleeting-plugin-magalu` (nome provisório, QST-010), um plugin
[fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) que permite ao GitLab Runner criar e
apagar máquinas virtuais na [Magalu Cloud](https://docs.magalu.cloud/docs/computing/virtual-machine/overview)
sob demanda, usando os executores
[Docker Autoscaler](https://docs.gitlab.com/runner/executors/docker_autoscaler/) e
[Instance](https://docs.gitlab.com/runner/executors/instance/).

O objetivo é não manter VMs de build ligadas 24/7: um *runner manager* pequeno fica sempre ligado e as
VMs de trabalho (*workers*) existem só enquanto há job ou durante a janela de ociosidade configurada.

O documento não contém código. Toda afirmação técnica aponta para a fonte. Conteúdo verificado em
2026-10-24 e revisado contra as fontes em 2026-10-25; a seção 11 lista o que ainda precisa ser
confirmado e a seção 14 registra o que mudou entre versões. A seção 0 define como o time de agentes
(Lead, Discovery, Dev, Validador) executa esta spec.

## 0. Instruções de execução e time de agentes

### 0.1 Como este documento é usado

Este documento é o prompt de entrada de um time de agentes. O agente que o recebe atua como **Lead**
e orquestra três subagentes com contexto próprio: **Discovery**, **Dev** e **Validador**. O Lead não
codifica; os subagentes não decidem escopo. Só o Lead edita este documento, e só nas seções 7.2
(decisões), 11 (questões) e 14 (histórico). Tudo que não está coberto aqui vira questão na seção 11,
não decisão silenciosa de agente.

### 0.2 Papéis

| Papel | Faz | Não faz | Modelo / esforço | Fallback |
|---|---|---|---|---|
| **Lead** | Lê a spec inteira, monta o plano com dono por arquivo, despacha tarefas, resolve conflito entre Dev e Validador, registra decisões em 7.2 e questões em 11, abre a MR. | Não escreve código nem testes. Não responde questão de fonte por conta própria: pede ao Discovery. | Claude Opus 5.5, high | Sonnet 5.5 |
| **Discovery** | Responde questões da seção 11 lendo fonte primária (código da fleeting, SDK, OpenAPI da Magalu, documentação do runner) e chamadas reais à API quando autorizadas. Entrega uma ficha de evidência por questão (0.5). Mantém a seção 13 atualizada via Lead. | Não codifica. Não decide: apresenta evidência e, se houver, inferência separada. | Claude Opus 5.5, high | Sonnet 5.5 |
| **Dev** | Implementa um item do plano por vez: código, testes unitários do próprio item, pipeline. Roda o gate rápido local antes de entregar (0.4, GATE 1). Entrega relatório de handoff (0.5). | Não altera a spec nem decide comportamento não especificado. Não instala Docker, JDK, nem sobe serviço local. Não faz merge. | Claude Opus 5.5, medium | Sonnet 5.5 |
| **Dev (tarefa mecânica)** | Scaffold a partir do plugin DigitalOcean, `go.mod`, `.gitlab-ci.yml`, Makefile, tabelas do README, renomeações em massa. | Lógica de `provider`, mapeamento de estado, cliente Magalu. | Codex | Sonnet 5.5 |
| **Validador** | Somente leitura. Lê o diff contra a spec, roda testes e lint, confere cada REQ/AC/SEC declarado no handoff, procura segredo em log e fixture (SEC-007, AC-008). Devolve veredito com achados por ID (0.5). | Não edita arquivo nenhum. Não reescreve o código do Dev. Não aprova por "parece certo": cada achado aponta `arquivo:linha` e o ID da spec. | Claude Opus 5.5, xhigh | Sonnet 5.5 |
| **Danilo (GATE 3)** | Aprova merge, decide QST-010, autoriza gasto na Magalu real (M2) e qualquer ação externa (push mirror, MR no GitLab oficial, contato com a Magalu). | | humano | |

### 0.3 Fluxo por tarefa

```
Lead: escolhe item do plano, confere se algum QST bloqueia
  └─ bloqueia → Discovery: ficha de evidência → Lead registra resposta em 11 → segue
  └─ não bloqueia → Dev: implementa + testes + GATE 1 → handoff
        └─ Validador: lê, roda, veredito
              ├─ APROVADO → Lead: commit em branch → GATE 2 (pipeline)
              │       └─ verde → Lead agrupa itens → MR → Danilo (GATE 3)
              └─ REPROVADO → Dev corrige (máx. 2 ciclos) → Validador
                      └─ 3º ciclo → Lead escala para Danilo com o impasse
```

Regras do fluxo:

- Uma tarefa = um item do plano = um dono. Dois subagentes nunca editam o mesmo arquivo na mesma
  rodada.
- Validador e Dev nunca falam direto; o Lead repassa o veredito com o contexto. Isso evita o Dev
  "negociar" achado.
- Discovery roda em paralelo ao Dev quando a questão não bloqueia o item em curso.
- Discovery e Validador recebem a spec, o diff e nada mais do histórico do Dev, para não herdarem a
  justificativa dele.

### 0.4 Gates

| Gate | Quem | O que precisa ser verdade |
|---|---|---|
| **GATE 0 · Discovery** | Discovery → Lead | QST-001 a QST-004, QST-010 e QST-011 respondidas com ficha de evidência antes de qualquer código de `provider`, `Init` ou criação de VM. Sem resposta, o Dev não inventa literal: a tarefa volta ao Lead. |
| **GATE 1 · local rápido** | Dev | `go build ./...`, `go vet ./...`, `go test ./...` passam na máquina de codificação. Sem Docker, sem JDK, sem Magalu real, sem banco. Se a tarefa parecer exigir isso, parar e perguntar. |
| **GATE 2 · pipeline** | Lead | Commit em branch; pipeline GitLab verde: `go vet`, golangci-lint, testes com cobertura, build `linux/amd64` e `linux/arm64`, empacotamento com `fleeting-artifact`. Validar uma mudança é pipeline verde, não execução local. |
| **GATE 3 · humano** | Danilo | Aprova a MR. Ninguém faz merge, cria tag, publica artefato, aciona push mirror ou gasta na Magalu sem OK explícito dele. |

### 0.5 Contratos de mensagem

**Ficha de evidência (Discovery → Lead)**, uma por questão:

```
QST-xxx
Resposta: <uma frase>
Evidência: <URL ou arquivo:linha> · <trecho citado> · <data de consulta>
Inferência (se houver): <o que não está escrito na fonte, marcado como tal>
Impacto na spec: <IDs de REQ/CON/4.x que mudam>
```

**Handoff (Dev → Lead)**:

```
Item do plano: <id>
Arquivos: <lista, com dono>
Cobre: <REQ/AC/SEC ids>
Testes adicionados: <arquivo:função>
GATE 1: <saída resumida de build/vet/test>
Não feito e por quê: <lista, ou "nada">
Dúvida de spec: <QST proposta, ou "nenhuma">
```

**Veredito (Validador → Lead)**:

```
Veredito: APROVADO | REPROVADO
Achados (mais grave primeiro):
  - [REQ-xxx | AC-xxx | SEC-xxx] <arquivo:linha> · <o que está errado> · <evidência ou inferência>
Conferido e OK: <ids>
Não conferido: <ids e motivo>
```

### 0.6 Regras que valem para todos

- **Fonte de verdade para literais**: valores de `status`, `state`, escopos de API key e formato de
  `user_data` vêm de chamada real à API ou da
  [referência OpenAPI de Virtual Machines](https://docs.magalu.cloud/api/virtual-machines). A página de
  conceitos não é fonte de literal.
- **Versões fixas**: Go `1.26.0`, conforme o `go.mod` da fleeting em 2026-10-25 (CMP-001). Atualizar
  só por decisão registrada em 7.2.
- **Segredos**: a API key da Magalu só existe como variável mascarada do CI e variável de ambiente no
  manager. Nunca em arquivo, fixture, log, mensagem entre agentes ou neste documento (SEC-001,
  SEC-007). Agente que precisar de credencial pede ao humano pelo canal seguro; nunca em texto.
- **Ações externas**: push para branch de trabalho é rotina. Abrir MR é do Lead. Merge, tag, release,
  push mirror, MR no repositório do GitLab Runner e contato com a Magalu só com OK de Danilo.
- **Evidência vs inferência**: toda afirmação sobre API, runner ou SDK vem de leitura da fonte, com
  link. O que for dedução é marcado como tal.
- **Fora da spec**: comportamento não coberto vira questão na seção 11 via Lead, nunca decisão de
  subagente.

### 0.7 Entrega da primeira rodada

Somente **M0 + M1**: GATE 0 fechado, esqueleto a partir do plugin DigitalOcean, cliente Magalu atrás
de interface com *fake*, testes unitários cobrindo todas as linhas de 4.2 e os casos de 6, pipeline
GitLab completa (GATE 2). Nenhuma chamada à Magalu real nesta rodada, exceto as leituras que o
Discovery precisar para GATE 0, e só com autorização de Danilo.

## 1. Propósito e escopo

### 1.1 Propósito

- Preencher uma lacuna: não existe fleeting plugin para a Magalu Cloud. Ver a
  [lista oficial de plugins](https://docs.gitlab.com/runner/fleet_scaling/fleeting/) (oficiais: AWS,
  Google Cloud, Azure; comunidade: vSphere, DigitalOcean). Uma busca em gitlab.com e github.com em
  2026-10-24 não encontrou nenhum projeto para Magalu.
- Publicar o plugin como projeto aberto da comunidade, com suporte *best-effort*, e usá-lo em produção
  no ambiente do mantenedor (*dogfooding*).

### 1.2 Escopo da v1

- Implementação da interface
  [`provider.InstanceGroup`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/provider/interface.go)
  para VMs Linux da Magalu Cloud.
- Conexão por SSH com os workers.
- Criação de VM a partir de imagem pública ou de snapshot.
- Rede: VPC, sub-rede, security groups e IPv4 público opcional, todos já existentes ou criados pela
  própria API de criação de VM.
- Distribuição como artefato OCI instalável com `gitlab-runner fleeting install`
  ([instruções](https://docs.gitlab.com/runner/fleet_scaling/fleeting/)).

### 1.3 Fora do escopo da v1

| Item | Motivo |
|---|---|
| Workers Windows / WinRM | Sem caso de uso do mantenedor; a interface suporta, fica para depois. |
| Capacidade `suspend_resume` | Ver CON-002. |
| Criar VPC, sub-rede, security group, NAT gateway ou chave SSH | Infra de base pertence ao IaC do usuário (ex.: [provider Terraform da Magalu](https://registry.terraform.io/providers/MagaluCloud/mgc/latest/docs)). O plugin só consome IDs. |
| Volumes de Block Storage extras nos workers | O disco local do tipo de máquina basta para a v1. |
| Um grupo de instâncias em várias regiões | Cada configuração de runner aponta para uma região. |
| Construir a imagem dos workers | O plugin consome imagem ou snapshot; a construção (ex.: [Packer na Magalu](https://docs.magalu.cloud/docs/computing/images/import-custom-images/automacao-com-packer-na-magalu-cloud)) é documentada, não implementada. |

### 1.4 Público

Mantenedores do plugin, quem opera GitLab Runner na Magalu Cloud e assistentes de IA usados no
desenvolvimento.

### 1.5 Premissas

- O runner manager roda em Linux, preferencialmente numa VM da Magalu na mesma VPC dos workers.
- O operador tem uma API key da Magalu com acesso ao produto Virtual Machine
  ([criação de API key](https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key)).
- O runner usa o fluxo de registro com *runner authentication token*
  ([new creation workflow](https://docs.gitlab.com/ci/runners/new_creation_workflow/)).

## 2. Definições

| Termo | Definição |
|---|---|
| Fleeting | Biblioteca do GitLab que abstrai grupos de instâncias de nuvem por plugins. [Repo](https://gitlab.com/gitlab-org/fleeting/fleeting), [design](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/DESIGN.md). |
| Plugin fleeting | Binário separado, carregado pelo runner via [go-plugin](https://github.com/hashicorp/go-plugin), que implementa `InstanceGroup` para uma nuvem. |
| Taskscaler | Componente do runner que decide quantas instâncias pedir ao plugin. [Repo](https://gitlab.com/gitlab-org/fleeting/taskscaler). |
| Runner manager | Processo `gitlab-runner` que busca jobs no GitLab e pede instâncias ao plugin. Fica sempre ligado. |
| Worker / instância | VM criada pelo plugin onde os jobs rodam. |
| ID de instância | String que o plugin devolve à fleeting para identificar uma VM. Na v1 é o UUID da VM na Magalu (REQ-015). |
| Grupo de instâncias | Conjunto de VMs gerenciadas por uma configuração `[[runners]]`. Identificado pelo plugin por nome e label (REQ-003). |
| Policy de autoscaling | Bloco `[[runners.autoscaler.policy]]` com `idle_count`, `idle_time`, `periods` ([referência](https://docs.gitlab.com/runner/configuration/advanced-configuration/)). |
| Status / State (Magalu) | Status é a operação em curso (Criando, Ligando, Excluindo...); State é o ciclo de vida (Ligado, Desligado, Suspenso, Erro). [Doc](https://docs.magalu.cloud/docs/computing/virtual-machine/concepts/status-and-states). |
| Desligar (Magalu `stop`) | Para a VM. Hoje sem cobrança ([preços](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)). |
| Suspender (Magalu `suspend`) | Congela a VM mantendo memória. Cobrada normalmente ([termos de serviço, 1.1.8](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud)). Não confundir com o `Suspend` do fleeting. |
| BV | Família *Balanced Value* de tipos de máquina ([tipos](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/instance-types)). |
| Artefato OCI | Pacote publicado num registry de containers; formato de distribuição de plugins ([fleeting-artifact](https://gitlab.com/gitlab-org/fleeting/fleeting-artifact)). |
| Best-effort | Suporte sem SLA, feito quando o mantenedor puder. Mesmo termo usado na tabela de plugins da comunidade do GitLab. |

## 3. Requisitos, restrições e diretrizes

### 3.1 Funcionais

- **REQ-001**: O plugin deve implementar todos os métodos de
  [`provider.InstanceGroup`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/provider/interface.go):
  `Init`, `Update`, `Increase`, `Decrease`, `ConnectInfo`, `Heartbeat`, `Suspend`, `Resume`,
  `Shutdown`. `Suspend` e `Resume` devem retornar `provider.ErrSuspendResumeNotSupported` na v1
  (CON-002), como faz o plugin DigitalOcean.
- **REQ-002**: `Init` deve validar a configuração e as credenciais com uma chamada de leitura à API
  antes de aceitar o grupo, e retornar `ProviderInfo` com: `ID` estável (região + nome do grupo),
  `MaxSize` igual a `max_size` da configuração (4.3), `Version` e `BuildInfo` preenchidos a partir da
  release, e `Capabilities` vazio na v1. Campos conforme
  [`interface.go`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/provider/interface.go).
- **REQ-003**: Cada VM criada deve receber um nome com o prefixo do grupo e um sufixo único, e uma
  *label* que identifica o grupo. A API aceita `labels` na criação
  ([SDK, `CreateRequest`](https://github.com/MagaluCloud/mgc-sdk-go/tree/main/compute)). O plugin só
  pode listar, conectar ou apagar VMs que tenham as duas marcas.
- **REQ-004**: `Increase(n)` deve pedir `n` VMs com: tipo de máquina, imagem **ou** snapshot,
  região, zona de disponibilidade (opcional), chave SSH, `user_data` lido de arquivo, VPC, sub-rede
  (opcional), security groups e IPv4 público (opcional). Deve retornar quantas criações foram aceitas,
  mesmo com falha parcial. O campo de rede do SDK (`Network` ou `NetworkProfile`, mutuamente
  exclusivos) e o encoding de `user_data` dependem de QST-011.
- **REQ-005**: `Decrease` deve apagar as VMs pedidas e liberar o IPv4 público que elas tenham, usando o
  parâmetro `delete_public_ip` da API (o [SDK](https://github.com/MagaluCloud/mgc-sdk-go/tree/main/compute)
  expõe isso no `Delete`). VM já inexistente conta como sucesso.
- **REQ-006**: `Update` deve listar as VMs do grupo com paginação e informar o estado de cada uma
  conforme a tabela da seção 4.2. O mapeamento é função pura do status/state atual; o plugin não
  guarda estado anterior por VM (D-007).
- **REQ-007**: `ConnectInfo` deve devolver o IPv4 privado como endereço interno e o IPv4 público,
  quando existir, como endereço externo, além do usuário padrão da imagem
  ([usuários padrão](https://docs.magalu.cloud/docs/computing/images/tutorials/default-username)).
- **REQ-008**: `Heartbeat` deve retornar `provider.ErrInstanceUnhealthy` (embrulhado com o motivo)
  quando a VM estiver em `Erro`, `Desligado`, `Suspenso` ou não existir mais. O runner então substitui
  a instância após `failure_threshold` falhas consecutivas
  ([referência do autoscaler](https://docs.gitlab.com/runner/configuration/advanced-configuration/)).
  Atenção: a verificação de saúde antes de entregar um job só acontece com a feature flag
  `FF_USE_FLEETING_ACQUIRE_HEARTBEATS`, cujo padrão é `false`
  ([feature flags](https://docs.gitlab.com/runner/configuration/feature-flags/)). A documentação deve
  mandar ligá-la (DOC-001).
- **REQ-009**: Uma VM que não chegar a `Ligado` dentro de `creation_timeout` (configurável) deve ser
  reportada como `timeout` e apagada. Antes de apagar, o plugin deve registrar no log as últimas linhas
  do log de boot ([init-logs](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs)).
- **REQ-010**: Erros de quota e de capacidade devem aparecer no log com o `error.slug` retornado pela
  API (ex.: `create_error_quota_vcpu`, ver
  [quota](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/quota) e
  [capacidade](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity)).
- **REQ-011**: `Shutdown` não apaga instâncias por conta própria. Quem decide é o runner, pela opção
  `delete_instances_on_shutdown`.
- **REQ-012**: Regiões suportadas: as listadas em
  [regiões e zonas](https://docs.magalu.cloud/docs/infrastructure/regions-and-zones/overview)
  (`br-se1`, `br-ne1`). Padrão: `br-se1`.
- **REQ-013**: Chave SSH na v1: nome de uma chave já cadastrada na conta
  ([chaves SSH](https://docs.magalu.cloud/docs/computing/ssh-keys/overview)) mais a chave privada no
  manager, via `connector_config` com `use_static_credentials = true` e `key_path`.
- **REQ-014**: O plugin deve aceitar labels extras definidas pelo operador e, quando disponível,
  associar [tags de faturamento](https://docs.magalu.cloud/docs/finops/bss/tags/tags-overview) para
  separar o custo dos workers no relatório (ver QST-005).
- **REQ-015**: O ID de instância devolvido à fleeting em `Update`, `Increase`, `Decrease`,
  `ConnectInfo` e `Heartbeat` é o UUID da VM na Magalu, nunca o nome. Precedente: o plugin
  DigitalOcean usa o ID numérico do droplet, não o nome
  ([provider.go](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean/-/blob/main/provider.go)).

### 3.2 Segurança

- **SEC-001**: A API key só deve ser lida da configuração do plugin ou de variável de ambiente, e
  nunca aparecer em log, mensagem de erro ou métrica.
- **SEC-002**: O conteúdo de `user_data` não deve ser logado: costuma carregar tokens.
- **SEC-003**: O plugin nunca deve agir sobre VMs fora do seu grupo (REQ-003). A API key da Magalu
  vale para o tenant inteiro, então essa é a única barreira entre o plugin e as outras VMs da conta
  (CON-005).
- **SEC-004**: A documentação deve recomendar uma API key dedicada ao plugin, com expiração e só os
  produtos necessários
  ([boas práticas](https://docs.magalu.cloud/docs/account-management/turia/turia-iam/organization/additional-explanations/api-keys-good-practice)).
- **SEC-005**: A documentação deve recomendar security group nos workers com SSH liberado só a partir
  do manager ([security groups](https://docs.magalu.cloud/docs/network/how-to/create-security-groups),
  [portas e SGs](https://docs.magalu.cloud/docs/network/additional-explanations/relation-ports-sg-vms)).
- **SEC-006**: Releases devem publicar checksums e assinatura
  ([assinatura no GitLab CI](https://docs.gitlab.com/ci/yaml/signing_examples/)).
- **SEC-007**: Repositório público: nenhum ID de tenant, chave, IP interno ou dado de cliente em
  código, testes, fixtures ou documentação.

### 3.3 Custo

- **CST-001**: A Magalu cobra VM por segundo e hoje não cobra VM desligada
  ([preços de VM](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)).
  VM suspensa é cobrada
  ([termos, 1.1.8](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud)). O plugin
  nunca deve chamar a ação `suspend` da Magalu.
- **CST-002**: IPv4 público, NAT gateway e tráfego de saída estão sem custo hoje, mas a Magalu avisa
  que pode começar a cobrar a qualquer momento
  ([preços de rede](https://docs.magalu.cloud/docs/network/prices)). O plugin deve liberar todo IP que
  criou (REQ-005) e suportar workers sem IP público, com saída por
  [NAT gateway](https://docs.magalu.cloud/docs/network/additional-explanations/natgw).
- **CST-003**: Em toda execução de `Update`, o plugin deve logar, em nível `info`, a contagem e os IDs
  de todas as VMs que carregam a label do grupo, e, em nível `warn`, todo IPv4 público reservado na
  conta que tenha a label do grupo e não esteja associado a VM nenhuma. O plugin não consegue saber
  quais VMs o runner "ainda conhece"; quem reconcilia isso é o próprio runner, que sem `state_storage`
  remove as instâncias existentes ao subir (seção 9). O objetivo deste log é dar ao operador um sinal
  de vazamento de custo verificável por `grep`.
- **CST-004**: A documentação deve trazer uma policy de exemplo com `idle_count = 0` fora do horário
  de trabalho e `idle_time` curto, aproveitando a cobrança por segundo.

### 3.4 Confiabilidade

- **REL-001**: Repetir com *backoff* exponencial em erros 5xx, 429 e falhas de rede, respeitando o
  cancelamento do `context`.
- **REL-002**: Operações idempotentes: apagar VM já apagada e criar dentro de uma chamada repetida não
  podem gerar VMs duplicadas além do pedido.
- **REL-003**: Limitar a taxa de chamadas à API dentro do plugin. A criação de instâncias já é
  limitada pelo runner em `[runners.autoscaler.scale_throttle]` (`limit`, `burst`,
  [referência](https://docs.gitlab.com/runner/configuration/advanced-configuration/)); o limiter do
  plugin existe para `Update`, `Heartbeat` e `ConnectInfo`, cujo volume cresce com o número de
  instâncias e com `update_interval`. Referência de implementação: o limiter do
  [plugin da Hetzner](https://gitlab.com/hetznercloud/fleeting-plugin-hetzner).
- **REL-004**: Falha numa VM não pode impedir a operação nas outras VMs da mesma chamada.

### 3.5 Compatibilidade

- **CMP-001**: Go `1.26.0`, versão do `go.mod` da
  [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/go.mod) em 2026-10-25, e a
  versão da biblioteca fleeting fixada no `go.mod` do plugin. Atualização de qualquer uma das duas é
  decisão registrada em 7.2, não ação automática.
- **CMP-002**: Binários para `linux/amd64` e `linux/arm64` são obrigatórios; outros sistemas são
  opcionais.
- **CMP-003**: Worker de referência: Ubuntu 24.04 da Magalu
  ([imagens](https://docs.magalu.cloud/docs/computing/images/general-overview)), com Docker
  ([instalação](https://docs.docker.com/engine/install/ubuntu/)) via
  [cloud-init](https://cloudinit.readthedocs.io/en/latest/) ou imagem pré-pronta.
- **CMP-004**: A versão mínima do GitLab Runner suportada deve ser declarada no README (QST-008).

### 3.6 Distribuição e versionamento

- **DST-001**: Artefato OCI em `registry.gitlab.com/codeinloop/<nome>` (nome conforme QST-010; caminho
  provisório até a decisão), gerado com
  [fleeting-artifact](https://gitlab.com/gitlab-org/fleeting/fleeting-artifact)
  ([container registry do GitLab](https://docs.gitlab.com/user/packages/container_registry/)).
- **DST-002**: Binários e checksums também anexados às releases do GitLab.
- **DST-003**: [SemVer](https://semver.org/lang/pt-BR/) e changelog no formato
  [Keep a Changelog](https://keepachangelog.com/pt-BR/1.1.0/).
- **DST-004**: Módulo Go `gitlab.com/codeinloop/<nome>` (nome conforme QST-010; provisório). O nome do
  módulo deve ser decidido antes do primeiro commit, pois mudá-lo depois quebra imports.
- **DST-005**: Repositório principal em `gitlab.com/codeinloop`, com
  [push mirror](https://docs.gitlab.com/user/project/repository/mirror/push/) para o GitHub. Issues e
  merge requests só no GitLab.

### 3.7 Licença

- **LIC-001**: Licença [MIT](https://opensource.org/license/mit). O código parte do
  [plugin da DigitalOcean](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean), também MIT: o
  aviso de copyright original deve ser mantido junto com o novo.
- **LIC-002**: O [mgc-sdk-go](https://github.com/MagaluCloud/mgc-sdk-go) é
  [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0). Os termos de atribuição dele devem ser
  respeitados nas distribuições binárias.

### 3.8 Documentação

- **DOC-001**: README com: tabela de todas as chaves de `plugin_config`, produtos necessários na API
  key, topologia de rede recomendada, exemplo de configuração do runner apontando para a
  [documentação do Docker Autoscaler](https://docs.gitlab.com/runner/executors/docker_autoscaler/),
  com `FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` no bloco `[runners.feature_flags]` e a explicação
  de por que (REQ-008), limitações conhecidas e *troubleshooting*.
- **DOC-002**: README em português e em inglês. A MR para a tabela de plugins do GitLab é em inglês
  (precedente: [MR do plugin DigitalOcean](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7191)).
- **DOC-003**: Declarar no README que o suporte é *best-effort*.

### 3.9 Restrições

- **CON-001**: A Magalu não tem grupo de instâncias nem autoscaling group. O plugin cria e apaga cada
  VM. Por isso a base é o plugin da DigitalOcean, que faz o mesmo, e não o da
  [AWS](https://gitlab.com/gitlab-org/fleeting/plugins/aws/-/blob/main/provider.go), que delega tudo
  ao Auto Scaling Group.
- **CON-002**: No GitLab Runner atual, `Suspend`/`Resume` do fleeting atende o recurso experimental de
  ambientes suspensos (`FF_SUSPENDABLE_ENVIRONMENTS`, padrão `false`, ver
  [feature flags](https://docs.gitlab.com/runner/configuration/feature-flags/), e
  `runtime_environment_ttl` em `[[runners]]` na
  [configuração avançada](https://docs.gitlab.com/runner/configuration/advanced-configuration/)), não
  um pool de VMs ociosas. Inferência: a fleeting documenta `Suspend`/`Resume` como *fire-and-forget*
  com transição observada por `Update`, mas não diz para que o runner os usa; a ligação com a flag
  vem da documentação do runner. Fica fora da v1. Se for implementado depois, deve usar `stop`/`start`
  da Magalu e nunca `suspend` (CST-001).
- **CON-003**: `registry.gitlab.com` e `registry-1.docker.io` não têm registro IPv6 (consulta DNS em
  2026-10-24; `gitlab.com` tem). Workers precisam de saída IPv4, por IP público ou NAT gateway.
- **CON-004**: A listagem de VMs da API filtra só por nome; o filtro por label é feito no plugin
  ([SDK, `ListOptions`](https://github.com/MagaluCloud/mgc-sdk-go/tree/main/compute)).
- **CON-005**: A API key é por tenant, com escopo por produto, sem permissão por recurso
  ([API keys](https://docs.magalu.cloud/docs/devops-tools/api-keys/overview)).
- **CON-006**: O callback de `Update` da fleeting recebe `(instance string, state State)` por VM e
  não oferece estado anterior; qualquer regra do tipo "manter o último estado" exigiria memória no
  plugin. A v1 não guarda memória por VM (D-007).

### 3.10 Diretrizes e padrões

- **PAT-001**: Estrutura do código igual à do
  [plugin da DigitalOcean](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean): `provider`,
  cliente interno com implementação *fake* para teste, conector SSH, `cmd/` com o `main`.
- **PAT-002**: Para robustez (limiter, organização por handlers), usar o
  [plugin da Hetzner](https://gitlab.com/hetznercloud/fleeting-plugin-hetzner) como referência.
  Outros exemplos de plugin que gerencia VM avulsa:
  [cloudscale](https://github.com/cloudscale-ch/fleeting-plugin-cloudscale),
  [Scaleway](https://github.com/codecentric/fleeting-plugin-scaleway),
  [OpenStack](https://github.com/sardinasystems/fleeting-plugin-openstack).
- **PAT-003**: Plugin mínimo de referência: o
  [fleeting-plugin-dummy](https://gitlab.com/gitlab-org/fleeting/fleeting/-/tree/main/plugin/fleeting-plugin-dummy).
- **GUD-001**: Conectar pelo IP privado, com manager e workers na mesma VPC
  ([VPC](https://docs.magalu.cloud/docs/network/overview)).
- **GUD-002**: Recomendar imagem pré-pronta (snapshot ou imagem customizada) para reduzir o tempo até
  o primeiro job ([snapshot](https://docs.magalu.cloud/docs/computing/images/snapshots/create-snapshot),
  [restaurar](https://docs.magalu.cloud/docs/computing/images/snapshots/restore-snapshot),
  [Packer](https://docs.magalu.cloud/docs/computing/images/import-custom-images/automacao-com-packer-na-magalu-cloud)).
  Snapshots de instância hoje não são cobrados
  ([preços de VM](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)).
- **GUD-003**: Recomendar `instance_ready_command` aguardando o fim do cloud-init antes do primeiro job
  ([referência do autoscaler](https://docs.gitlab.com/runner/configuration/advanced-configuration/)).

## 4. Interfaces e contratos

### 4.1 Interface fleeting e comportamento esperado na Magalu

Fonte: [`provider/interface.go`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/provider/interface.go).

| Método | Comportamento na Magalu | Requisitos |
|---|---|---|
| `Init` | Valida config e API key; devolve `ProviderInfo` completo. | REQ-002 |
| `Update` | Lista VMs do grupo (nome + label), mapeia estado (4.2), loga inventário e IPs soltos. | REQ-006, REQ-015, CST-003 |
| `Increase` | Cria `n` VMs; retorna quantas foram aceitas. | REQ-004 |
| `Decrease` | Apaga VMs (por UUID) e IPs públicos; retorna IDs aceitos. | REQ-005, REQ-015 |
| `ConnectInfo` | IP privado, IP público, usuário, protocolo SSH. | REQ-007 |
| `Heartbeat` | `ErrInstanceUnhealthy` em `Erro`/`Desligado`/`Suspenso`/inexistente. | REQ-008 |
| `Suspend` / `Resume` | `ErrSuspendResumeNotSupported`. | CON-002 |
| `Shutdown` | Libera recursos do plugin; não apaga VMs. | REQ-011 |

### 4.2 Mapeamento de estado

Estados da Magalu conforme
[status e estados](https://docs.magalu.cloud/docs/computing/virtual-machine/concepts/status-and-states);
estados do fleeting conforme a interface (`StateCreating`, `StateRunning`, `StateDeleting`,
`StateDeleted`, `StateTimeout`; `StateSuspending`/`StateSuspended`/`StateResuming` não são usados na
v1). Os valores literais retornados pela API estão pendentes (QST-001). O mapeamento é função pura do
par (status, state) atual (CON-006).

| Magalu (status / state) | Fleeting `State` | Observação |
|---|---|---|
| Status Criando, Pendente, Ligando | `creating` | |
| State Ligado, sem operação em curso | `running` | |
| Status Excluindo | `deleting` | |
| VM não encontrada | `deleted` | |
| Passou de `creation_timeout` sem chegar a Ligado | `timeout` | O plugin apaga a VM (REQ-009). |
| State Erro, Desligado ou Suspenso; status Desligando, Suspendendo, Rebooting, Redimensionando | `running` | `Heartbeat` reporta não saudável (REQ-008) e o runner substitui a VM por `Decrease`, que a apaga. Ver D-007 para por que não é `deleting`. |

### 4.3 Configuração do plugin (`plugin_config`), proposta

| Chave | Obrigatória | Descrição |
|---|---|---|
| `name` | sim | Nome do grupo; prefixo dos nomes e valor da label (REQ-003). |
| `region` | não | `br-se1` (padrão) ou `br-ne1`. |
| `api_key` | não* | API key. *Obrigatória se a variável de ambiente não existir. |
| `machine_type` | sim | Ex.: tipo BV ([tipos](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/instance-types)). |
| `image` | sim* | Nome da imagem. *Exclusiva com `snapshot_id`. |
| `snapshot_id` | sim* | Snapshot de origem. *Exclusiva com `image`. |
| `availability_zone` | não | Zona; vazio deixa a Magalu escolher. |
| `vpc_id` | não | VPC; vazio usa a VPC padrão. |
| `subnet_id` | não | Sub-rede da VPC. |
| `security_group_ids` | não | Lista de SGs da interface primária. |
| `associate_public_ip` | não | Cria IPv4 público por VM (padrão: falso). |
| `ssh_key_name` | sim | Chave cadastrada na conta (REQ-013). |
| `user_data_file` | não | Caminho de arquivo cloud-init no manager. |
| `labels` | não | Labels extras. |
| `max_size` | sim | Teto de VMs do grupo do ponto de vista do plugin. Vira `ProviderInfo.MaxSize`. Ver 4.4 para a relação com `max_instances`. |
| `creation_timeout` | não | Tempo até `timeout` (REQ-009). Padrão sugerido: 5 min, igual ao `creation_wait_timeout` do plugin DigitalOcean. |

### 4.4 Configuração do runner que o plugin espera

Campos de [`[runners.autoscaler]`, `connector_config` e `policy`](https://docs.gitlab.com/runner/configuration/advanced-configuration/):
`plugin`, `capacity_per_instance`, `max_use_count`, `max_instances`, `instance_ready_command`,
`delete_instances_on_shutdown`, `failure_threshold`, `update_interval`; no conector, `protocol = ssh`,
`username`, `key_path`, `use_static_credentials = true`, `use_external_addr`; nas policies, `periods`,
`timezone`, `idle_count`, `idle_time`. Em `[runners.feature_flags]`,
`FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true` (REQ-008).

**Dois tetos.** `max_size` (plugin, 4.3) é o teto que o plugin declara em `ProviderInfo.MaxSize`;
`max_instances` (runner) é o teto que o taskscaler aplica, com `0` = ilimitado. O limite efetivo é o
menor dos dois. A documentação deve recomendar `max_instances` explícito e igual ou menor que
`max_size`, e `Init` deve logar `MaxSize` para o operador conferir.

### 4.5 APIs da Magalu consumidas

| Operação | Uso | Fonte |
|---|---|---|
| Criar instância | `Increase` | [API VM](https://docs.magalu.cloud/api/virtual-machines), [SDK compute](https://pkg.go.dev/github.com/MagaluCloud/mgc-sdk-go/compute) |
| Listar instâncias (paginado, filtro por nome) | `Update`, `Init` | idem |
| Detalhar instância (com interfaces de rede) | `ConnectInfo`, `Heartbeat` | idem |
| Apagar instância com `delete_public_ip` | `Decrease` | idem |
| Log de boot | REQ-009 | [init-logs](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs) |
| Listar tipos e imagens | Validação no `Init` | [API VM](https://docs.magalu.cloud/api/virtual-machines) |
| Rede (consulta de IPs, SGs, IPs públicos reservados) | Validação, `ConnectInfo`, CST-003 | [API Network](https://docs.magalu.cloud/api/network) |

### 4.6 Topologia de referência

- Uma VM pequena e sempre ligada com o runner manager e o plugin, na VPC dos workers.
- Workers criados pelo plugin na mesma VPC, com SG que aceita SSH só do manager (SEC-005).
- Saída dos workers para a internet por IPv4 público por VM ou por NAT gateway (CON-003).
- Infra de base (VPC, SG, chave SSH, manager) declarada em Terraform pelo usuário
  ([provider mgc](https://registry.terraform.io/providers/MagaluCloud/mgc/latest/docs)).

## 5. Critérios de aceite

- **AC-001**: Dado um runner com o plugin e `idle_count = 0`, quando nenhum job chega por mais que
  `idle_time`, então nenhuma VM do grupo existe na conta.
- **AC-002**: Dado um grupo sem VMs, quando um job entra na fila, então o plugin cria uma VM e o job
  termina com sucesso nela.
- **AC-003**: Dada uma VM criada com IPv4 público, quando o plugin a remove, então nem a VM nem o IP
  continuam existindo na conta.
- **AC-004**: Dada uma VM da conta fora do grupo, com nome parecido mas sem a label, quando o plugin
  roda `Update` e `Decrease`, então essa VM não é listada nem alterada.
- **AC-005**: Dada uma quota de vCPU esgotada, quando o plugin tenta criar VMs, então o log mostra o
  `error.slug` e o plugin retorna sucesso parcial sem travar.
- **AC-006**: Dada uma VM que não liga dentro de `creation_timeout`, então o log mostra o trecho do
  log de boot e a VM é apagada.
- **AC-007**: O plugin nunca chama a ação `suspend` da Magalu (verificável no cliente fake e nos logs
  de integração).
- **AC-008**: Nenhum log, erro ou métrica contém a API key ou o conteúdo de `user_data`.
- **AC-009**: Uma release instala com `gitlab-runner fleeting install` a partir do registry do GitLab.
- **AC-010**: Dada uma VM do grupo desligada manualmente no console e o runner com
  `FF_USE_FLEETING_ACQUIRE_HEARTBEATS = true`, quando um job chega, então nenhum job é entregue a
  essa VM, ela é apagada após `failure_threshold` e uma VM nova a substitui.
- **AC-011**: Todo ID devolvido pelo plugin em `Update`, `Increase` e `Decrease` é um UUID aceito
  pelo endpoint de detalhe de instância da Magalu (REQ-015).

## 6. Estratégia de testes

- **Unitários**: cliente Magalu atrás de uma interface com implementação *fake*, como em
  `internal/doclient/fake` do
  [plugin DigitalOcean](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean). Cobrir mapeamento
  de estado (todas as linhas de 4.2), filtro por label, falha parcial, idempotência, mascaramento de
  segredos e o log de inventário de CST-003.
- **Integração**: harness oficial
  [`integration.go`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/integration/integration.go)
  contra a Magalu real, num pipeline agendado e manual, com tenant ou API key dedicados e limite de
  gasto. Um job de limpeza apaga qualquer VM e qualquer IP público com a label de teste.
- **Ponta a ponta**: runner com Docker Autoscaler e o plugin executando um pipeline real no ambiente
  do mantenedor antes de cada release maior.
- **Análise estática**: `go vet` e [golangci-lint](https://golangci-lint.run/) no CI.
- **Cobertura**: meta inicial de 70% nos pacotes de provider e cliente.
- **CI/CD**: GitLab CI no próprio projeto, rodando nos runners criados pelo próprio plugin depois da
  primeira versão estável. Até lá, nos runners já existentes. Nenhuma etapa exige Docker nem JDK na
  máquina de quem codifica.

## 7. Justificativa e contexto

### 7.1 Por que autoscaling e não horário fixo ou VM 24/7

A cobrança por segundo e a VM desligada sem custo
([preços](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing))
fazem o custo acompanhar o uso real. O autoscaling do GitLab
([visão geral](https://docs.gitlab.com/runner/runner_autoscale/)) cobre isso sem scripts próprios de
liga/desliga. Experiências anteriores do mantenedor com "desligar por ociosidade e religar quando
chega job" mostraram fila longa no religamento e job morto no meio do pull de imagem. O
autoscaler resolve isso porque só entrega job a uma instância já pronta.

### 7.2 Registro de decisões

| ID | Decisão | Alternativas descartadas | Motivo |
|---|---|---|---|
| D-001 | Docker Autoscaler + plugin próprio | VM 24/7; criar/destruir por horário via Terraform; webhook do GitLab religando VM parada | Escala a zero sem lógica própria de fila; conteúdo útil para a comunidade. |
| D-002 | Base no plugin DigitalOcean | Fork do plugin AWS | AWS depende de Auto Scaling Group (CON-001). |
| D-003 | Repo novo com atribuição, não fork no GitLab | Fork do projeto DigitalOcean | Não haverá contribuição de volta para o projeto de origem. |
| D-004 | GitLab principal, espelho no GitHub | Só GitHub | Público de GitLab Runner, registry e tabela de plugins no GitLab; CI no próprio plugin. |
| D-005 | Suporte *best-effort* | Suporte amplo com SLA | Mesmo padrão dos plugins da comunidade; caminho para suporte amplo é a Magalu adotar o projeto (7.3). |
| D-006 | `suspend_resume` fora da v1 | Implementar com `stop`/`start` | O runner usa essa capacidade para um recurso experimental (CON-002). |
| D-007 | VM em Erro/Desligado/Suspenso mapeia para `running` e `Heartbeat` a reprova | (a) "manter o último estado conhecido"; (b) mapear para `deleting`, como o DigitalOcean faz com `off` | (a) exige memória por VM que o callback de `Update` não oferece (CON-006). (b) faz o runner esperar a VM sumir sozinha sem nunca chamar `Decrease`: a VM parada vira órfã. Com `running` + `Heartbeat` falhando, o runner chama `Decrease` e o plugin apaga a VM. Depende de `FF_USE_FLEETING_ACQUIRE_HEARTBEATS` (REQ-008). |
| D-008 | ID de instância é o UUID da VM | Nome da VM | Nome é escolhido pelo plugin e pode colidir ou ser renomeado; UUID é o que a API usa em detalhe e exclusão. Mesmo padrão do DigitalOcean (REQ-015). |
| D-009 | Limiter do plugin cobre leituras; criação fica com `scale_throttle` do runner | Limiter único no plugin para tudo | Evita dois controles sobre a mesma operação; o volume que escala com N instâncias é o de leitura (REL-003). |
| D-010 | Nome do projeto `fleeting-plugin-magalucloud` (QST-010). Módulo Go `gitlab.com/codeinloop/fleeting-plugin-magalucloud`; artefato OCI `registry.gitlab.com/codeinloop/fleeting-plugin-magalucloud` | `fleeting-plugin-magalu` | Decisão de Danilo em 2026-10-24. Fecha DST-001 e DST-004. |
| D-011 | Convenções: código (identificadores, comentários, mensagens de log e erro) em inglês; commits em [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/); [SemVer](https://semver.org/lang/pt-BR/); branches semânticas (`feat/`, `fix/`, `chore/`, `docs/`, `test/`, `ci/`, `refactor/`) | Código em português; commits livres | Decisão de Danilo em 2026-10-24. Projeto público e voltado à comunidade (DOC-002). A spec segue em português. |
| D-012 | Processo segue o [DORA 2025](https://dora.dev/research/2025/dora-report/) (*State of AI-assisted Software Development*): lotes pequenos (um item do plano = uma branch = uma MR), controle de versão forte, pipeline como plataforma de qualidade (GATE 2) e postura explícita sobre uso de IA no repositório (`CONTRIBUTING.md` declara o time de agentes da seção 0) | Uma MR grande por marco | Pedido de Danilo em 2026-10-24. MRs pequenas tornam o GATE 3 rápido de revisar. |
| D-013 | Projeto `gitlab.com/codeinloop/fleeting-plugin-magalucloud` criado **privado** via `glab` em 2026-10-24; tornar público é decisão de Danilo, no máximo em M4 | Criar público já | Expor código em andamento não tem volta; começar privado mantém as duas opções abertas. |
| D-014 | Toolchain local Go `1.26.0` instalado via winget para o GATE 1 | Go portátil; só pipeline | Decisão de Danilo em 2026-10-24. Mantém CMP-001. |

### 7.3 Comunidade e caminho de longo prazo

Hetzner ([plugin](https://gitlab.com/hetznercloud/fleeting-plugin-hetzner)) e cloudscale
([plugin](https://github.com/cloudscale-ch/fleeting-plugin-cloudscale)) mantêm os plugins das próprias
nuvens. A Magalu mantém o [SDK Go](https://github.com/MagaluCloud/mgc-sdk-go), o
[provider Terraform](https://github.com/MagaluCloud/terraform-provider-mgc) e o CLI abertos. Depois de
o plugin rodar em produção, apresentar o projeto à Magalu para adoção, co-manutenção ou patrocínio. O
projeto também será base de conteúdo (vídeo) do canal codeinloop.

## 8. Dependências e integrações externas

### Sistemas externos
- **EXT-001**: GitLab Runner com executor Docker Autoscaler ou Instance
  ([instalação](https://docs.gitlab.com/runner/install/)).
- **EXT-002**: GitLab.com (repositório, CI, container registry, releases).

### Serviços de terceiros
- **SVC-001**: API de Virtual Machines da Magalu ([referência](https://docs.magalu.cloud/api/virtual-machines)).
- **SVC-002**: API de Network da Magalu ([referência](https://docs.magalu.cloud/api/network)).
- **SVC-003**: ID Magalu para API keys ([visão geral](https://docs.magalu.cloud/docs/devops-tools/api-keys/overview)).

### Infraestrutura
- **INF-001**: VM do runner manager sempre ligada (tipo BV pequeno).
- **INF-002**: VPC, security groups e chave SSH na Magalu, criados fora do plugin.
- **INF-003**: Conta Magalu de teste com limite de gasto para os testes de integração.

### Plataforma
- **PLT-001**: Go `1.26.0` e biblioteca fleeting (CMP-001); SDK [mgc-sdk-go](https://github.com/MagaluCloud/mgc-sdk-go) (v1.x em 2026-10-24).
- **PLT-002**: [go-plugin](https://github.com/hashicorp/go-plugin), usado pela fleeting.

### Conformidade
- **COM-001**: Licenças MIT (plugin, base DigitalOcean) e Apache-2.0 (SDK) (LIC-001, LIC-002).
- **COM-002**: [Termos de serviço da Magalu Cloud](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud).

## 9. Casos de borda

| Caso | Comportamento esperado |
|---|---|
| Runner reinicia com VMs do grupo existentes | Sem `state_storage` (padrão), a documentação do runner diz que "as instâncias fleeting existentes são removidas imediatamente por segurança"; com `state_storage.enabled = true`, "se uma instância existe quando o GitLab Runner sobe, ela não é apagada" ([state_storage](https://docs.gitlab.com/runner/configuration/advanced-configuration/)). O plugin só precisa listar corretamente. |
| Duas configurações de runner com o mesmo `name` | `Init` deve avisar; documentação exige nome único por tenant. |
| VM apagada manualmente no console | `Update` reporta `deleted`; `Decrease` trata como sucesso. |
| VM desligada manualmente no console | `Update` reporta `running`; `Heartbeat` reporta não saudável; runner chama `Decrease` após `failure_threshold`; plugin apaga (D-007, AC-010). |
| API indisponível durante `Decrease` | Retentativa (REL-001); IDs não confirmados voltam na próxima chamada. |
| Quota esgotada no meio de um `Increase(3)` | Retorna 1 ou 2 aceitas, com `error.slug` no log (REQ-010). |
| Imagem ou tipo de máquina inexistente na região | `Init` falha com mensagem clara (REQ-002). |
| IP público não liberado por falha de rede | Aparece no log de IPs soltos nas execuções seguintes de `Update` (CST-003). |
| `max_instances` do runner maior que `max_size` do plugin | Vale `max_size`; `Init` loga o valor (4.4). |
| Magalu passa a cobrar VM desligada ou IP público | Sem impacto no plugin (ele apaga as VMs); revisar recomendações de custo no README. |

## 10. Critérios de validação

- Todos os itens AC-001 a AC-011 passam no ambiente de integração.
- Testes unitários e lint passam no CI; cobertura atende a seção 6.
- README cobre DOC-001 a DOC-003 e não contém dados proibidos por SEC-007.
- Release publicada atende DST-001 a DST-003 e SEC-006.
- Uma semana de uso no ambiente do mantenedor sem VM ou IP órfão na conta, verificado pelo log de
  CST-003.

## 11. Questões em aberto

| ID | Pergunta | Como responder | Bloqueia |
|---|---|---|---|
| QST-001 | Quais são os valores literais de `status` e `state` retornados pela API? A página de conceitos dá nomes em português com inglês entre parênteses (e duas variantes para "Criando": Provisioning/Creating) sem afirmar que são os literais. | Chamadas reais ou [API VM](https://docs.magalu.cloud/api/virtual-machines). | 4.2, REQ-006, REQ-008 |
| QST-002 | O filtro `name` da listagem é exato ou por prefixo? | Teste real. | REQ-006 |
| QST-003 | Existe limite de requisições da API de VM? Qual? | Não achado na documentação; perguntar ao suporte. | REL-003 |
| QST-004 | Nomes exatos dos escopos da API key para Virtual Machine e Network. | Console do [ID Magalu](https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key). | REQ-002, SEC-004 |
| QST-005 | Tags de faturamento podem ser associadas pela API no momento da criação? | [Associar tags](https://docs.magalu.cloud/docs/finops/bss/tags/attach-tags). | REQ-014 |
| QST-006 | Tempo médio de criação de uma VM BV em `br-se1`, com imagem pública e com snapshot? | Medir nos testes de integração. | Padrão de `creation_timeout` |
| QST-007 | Gerenciar a chave SSH automaticamente (cadastrar no `Init` ou injetar por `user_data`)? | Decidir depois da v1. | Nada na v1 |
| QST-008 | Versão mínima do GitLab Runner? | Conferir recursos usados (`FF_USE_FLEETING_ACQUIRE_HEARTBEATS`, `failure_threshold`, `scale_throttle`) contra o histórico da [configuração avançada](https://docs.gitlab.com/runner/configuration/advanced-configuration/). | CMP-004 |
| QST-009 | Workers só com IPv6 são viáveis quando os registries tiverem IPv6? | Reavaliar CON-003 periodicamente; [desativar IPv6](https://docs.magalu.cloud/docs/network/how-to/how-to-disable-ipv6) mostra que a VPC entrega IPv6 por padrão. | Nada na v1 |
| QST-010 | Nome final do projeto: `fleeting-plugin-magalu` ou `fleeting-plugin-magalucloud`? | Decisão do mantenedor **antes do primeiro commit**, porque fixa o módulo Go (DST-004) e o caminho OCI (DST-001). | DST-001, DST-004, M1 |
| QST-011 | No `CreateRequest` do SDK, `Network` e `NetworkProfile` são mutuamente exclusivos: qual atende VPC + sub-rede + SGs + IP público? E `UserData` vai em texto puro ou base64? O SDK não documenta o encoding. | Ler [`compute/instances.go`](https://github.com/MagaluCloud/mgc-sdk-go/blob/main/compute/instances.go) e a [API VM](https://docs.magalu.cloud/api/virtual-machines); confirmar com uma criação real. | REQ-004, M1 |

### 11.1 Respostas registradas

```
QST-010
Resposta: fleeting-plugin-magalucloud.
Evidência: decisão de Danilo (GATE 3) · "fleeting-plugin-magalucloud" · 2026-10-24
Inferência (se houver): nenhuma
Impacto na spec: DST-001, DST-004 deixam de ser provisórios (D-010)
```

## 12. Marcos

| Marco | Entrega |
|---|---|
| M0 | Este documento revisado; QST-001 a QST-004, QST-010 e QST-011 respondidas. |
| M1 | Esqueleto a partir do plugin DigitalOcean, cliente fake, testes unitários, pipeline GitLab (vet, lint, testes, build amd64/arm64, fleeting-artifact). |
| M2 | Integração contra a Magalu real (AC-001 a AC-008, AC-010, AC-011). |
| M3 | Uso em produção no ambiente do mantenedor por uma semana (seção 10). |
| M4 | Release OCI pública (AC-009), espelho no GitHub, MR para a [tabela de plugins](https://docs.gitlab.com/runner/fleet_scaling/fleeting/). |
| M5 | Contato com a Magalu (7.3) e vídeo. |

## 13. Referências

### GitLab Runner e fleeting
- [GitLab Runner Autoscaling](https://docs.gitlab.com/runner/runner_autoscale/)
- [Fleeting: plugins e instalação](https://docs.gitlab.com/runner/fleet_scaling/fleeting/)
- [Fleet scaling](https://docs.gitlab.com/runner/fleet_scaling/)
- [Docker Autoscaler executor](https://docs.gitlab.com/runner/executors/docker_autoscaler/)
- [Instance executor](https://docs.gitlab.com/runner/executors/instance/)
- [Configuração avançada (autoscaler, policy, connector, state storage, scale_throttle)](https://docs.gitlab.com/runner/configuration/advanced-configuration/)
- [Feature flags do runner](https://docs.gitlab.com/runner/configuration/feature-flags/)
- [Registro com runner authentication token](https://docs.gitlab.com/ci/runners/new_creation_workflow/)
- [Biblioteca fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) e seu [`go.mod`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/go.mod)
- [Interface `InstanceGroup`](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/provider/interface.go)
- [DESIGN.md da fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/DESIGN.md)
- [Harness de integração](https://gitlab.com/gitlab-org/fleeting/fleeting/-/blob/main/integration/integration.go)
- [Plugin dummy](https://gitlab.com/gitlab-org/fleeting/fleeting/-/tree/main/plugin/fleeting-plugin-dummy)
- [fleeting-artifact](https://gitlab.com/gitlab-org/fleeting/fleeting-artifact)
- [taskscaler](https://gitlab.com/gitlab-org/fleeting/taskscaler)

### Plugins de referência
- [DigitalOcean (base)](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean) e seu [`provider.go`](https://gitlab.com/alexqrid/fleeting-plugin-digitalocean/-/blob/main/provider.go)
- [Hetzner](https://gitlab.com/hetznercloud/fleeting-plugin-hetzner)
- [AWS](https://gitlab.com/gitlab-org/fleeting/plugins/aws) e o [`provider.go`](https://gitlab.com/gitlab-org/fleeting/plugins/aws/-/blob/main/provider.go)
- [cloudscale](https://github.com/cloudscale-ch/fleeting-plugin-cloudscale)
- [Scaleway](https://github.com/codecentric/fleeting-plugin-scaleway)
- [OpenStack](https://github.com/sardinasystems/fleeting-plugin-openstack)
- [MR que adicionou o DigitalOcean à tabela](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7191)

### Magalu Cloud
- [Visão geral de VMs](https://docs.magalu.cloud/docs/computing/virtual-machine/overview)
- [Status e estados](https://docs.magalu.cloud/docs/computing/virtual-machine/concepts/status-and-states)
- [Preços de VM](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/pricing)
- [Tipos de instância](https://docs.magalu.cloud/docs/computing/virtual-machine/instance-types-and-pricing/instance-types)
- [Desligar instância](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/stop-instance)
- [Suspender instância](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/suspend-instance)
- [Excluir instância](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/delete-instance)
- [Logs de boot](https://docs.magalu.cloud/docs/computing/virtual-machine/how-to/manage-instances/init-logs)
- [Troubleshooting: quota](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/quota), [capacidade](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/capacity), [boot](https://docs.magalu.cloud/docs/computing/virtual-machine/troubleshooting/boot)
- [Imagens](https://docs.magalu.cloud/docs/computing/images/general-overview), [usuário padrão](https://docs.magalu.cloud/docs/computing/images/tutorials/default-username)
- [Criar snapshot](https://docs.magalu.cloud/docs/computing/images/snapshots/create-snapshot), [restaurar snapshot](https://docs.magalu.cloud/docs/computing/images/snapshots/restore-snapshot)
- [Packer na Magalu](https://docs.magalu.cloud/docs/computing/images/import-custom-images/automacao-com-packer-na-magalu-cloud)
- [Chaves SSH](https://docs.magalu.cloud/docs/computing/ssh-keys/overview)
- [Rede: visão geral](https://docs.magalu.cloud/docs/network/overview), [preços](https://docs.magalu.cloud/docs/network/prices), [NAT gateway](https://docs.magalu.cloud/docs/network/additional-explanations/natgw)
- [Security groups: criar](https://docs.magalu.cloud/docs/network/how-to/create-security-groups), [portas e SGs](https://docs.magalu.cloud/docs/network/additional-explanations/relation-ports-sg-vms)
- [Reservar IP público](https://docs.magalu.cloud/docs/network/how-to/reserve-public-ip), [desativar IPv6](https://docs.magalu.cloud/docs/network/how-to/how-to-disable-ipv6)
- [API keys: visão geral](https://docs.magalu.cloud/docs/devops-tools/api-keys/overview), [criar](https://docs.magalu.cloud/docs/devops-tools/api-keys/how-to/other-products/create-api-key), [boas práticas](https://docs.magalu.cloud/docs/account-management/turia/turia-iam/organization/additional-explanations/api-keys-good-practice)
- [SDKs do ID Magalu](https://docs.magalu.cloud/docs/account-management/id-magalu/how-to/id-magalu-sdks)
- [Tags: visão geral](https://docs.magalu.cloud/docs/finops/bss/tags/tags-overview), [associar](https://docs.magalu.cloud/docs/finops/bss/tags/attach-tags)
- [API de preços](https://docs.magalu.cloud/docs/finops/bss/price/pricing-api), [API de consumo](https://docs.magalu.cloud/docs/finops/bss/billing-info/consumption-api)
- [Regiões e zonas](https://docs.magalu.cloud/docs/infrastructure/regions-and-zones/overview)
- [API Virtual Machines](https://docs.magalu.cloud/api/virtual-machines), [API Network](https://docs.magalu.cloud/api/network)
- [mgc-sdk-go](https://github.com/MagaluCloud/mgc-sdk-go), [pacote compute](https://github.com/MagaluCloud/mgc-sdk-go/tree/main/compute), [`compute/instances.go`](https://github.com/MagaluCloud/mgc-sdk-go/blob/main/compute/instances.go), [pkg.go.dev](https://pkg.go.dev/github.com/MagaluCloud/mgc-sdk-go/compute)
- [Provider Terraform](https://registry.terraform.io/providers/MagaluCloud/mgc/latest/docs) e [`resource_instances.go` v0.56.0](https://github.com/MagaluCloud/terraform-provider-mgc/blob/v0.56.0/mgc/virtualmachines/resource_instances.go)
- [Termos de serviço](https://magalu.cloud/termos-legais/termos-de-servicos-magalu-cloud)

### Ferramentas e padrões
- [go-plugin](https://github.com/hashicorp/go-plugin)
- [Módulos Go](https://go.dev/ref/mod)
- [golangci-lint](https://golangci-lint.run/)
- [Docker no Ubuntu](https://docs.docker.com/engine/install/ubuntu/)
- [cloud-init](https://cloudinit.readthedocs.io/en/latest/)
- [Container registry do GitLab](https://docs.gitlab.com/user/packages/container_registry/)
- [Push mirror do GitLab](https://docs.gitlab.com/user/project/repository/mirror/push/)
- [Assinatura de artefatos no GitLab CI](https://docs.gitlab.com/ci/yaml/signing_examples/)
- [SemVer](https://semver.org/lang/pt-BR/), [Keep a Changelog](https://keepachangelog.com/pt-BR/1.1.0/)
- [MIT](https://opensource.org/license/mit), [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0)

## 14. Histórico de alterações

### 0.2.1 (2026-10-24) — execução, primeira rodada (Lead)

| # | Onde | Mudança |
|---|---|---|
| 1 | 7.2, 11.1 | QST-010 respondida: `fleeting-plugin-magalucloud` (D-010). |
| 2 | 7.2 | Convenções de código, commit, versão e branch (D-011); processo DORA 2025 (D-012). |
| 3 | 7.2 | Projeto GitLab criado privado (D-013); Go 1.26.0 local via winget (D-014). |

### 0.2 (2026-10-25) — revisão contra fontes

Verificado em 2026-10-25: `provider/interface.go` e `go.mod` da fleeting, configuração avançada e
feature flags do GitLab Runner, tabela de plugins fleeting, `provider.go` do plugin DigitalOcean,
página de status e estados da Magalu, `compute/instances.go` do mgc-sdk-go.

| # | Onde | Mudança |
|---|---|---|
| 1 | 4.2, REQ-006, CON-006, D-007 | Erro/Desligado/Suspenso deixam de "manter o último estado" (exigia memória que o callback de `Update` não dá) e passam a `running`, com `Heartbeat` reprovando. Mapear para `deleting`, como o DigitalOcean, deixaria VM parada órfã. |
| 2 | REQ-008, DOC-001, 4.4, AC-010 | `Heartbeat` antes de entregar job depende de `FF_USE_FLEETING_ACQUIRE_HEARTBEATS`, padrão `false`. README e exemplo de config passam a ligá-la. |
| 3 | REQ-002 | `ProviderInfo` com `Version`, `BuildInfo` e `Capabilities` vazio, conforme a interface. |
| 4 | REQ-015, D-008, AC-011, seção 2 | ID de instância é o UUID da VM, nunca o nome. |
| 5 | CST-003, 4.5, seção 6, seção 10 | "VMs que o runner não conhece" não é observável pelo plugin; trocado por log de inventário por label e de IPs públicos sem VM. |
| 6 | DST-001, DST-004, QST-010, introdução | Nome do projeto marcado como provisório onde já estava fixado; decisão movida para antes do primeiro commit. |
| 7 | 4.3, 4.4, seção 9 | Relação entre `max_size` (plugin) e `max_instances` (runner) definida: vale o menor. |
| 8 | REQ-004, QST-011 | `Network` vs `NetworkProfile` no SDK e encoding de `user_data` viraram questão bloqueante de M1. |
| 9 | REL-003, D-009 | Limiter do plugin restrito a leituras; criação fica com `scale_throttle` do runner. |
| 10 | Seção 0, CMP-001, PLT-001, seção 6, M0, M1 | Time de agentes (Lead, Discovery, Dev, Validador) com papéis, modelos, gates 0 a 3 e contratos de mensagem; Go fixado em `1.26.0`; M1 inclui a pipeline; sem Docker nem Magalu real na primeira rodada. |
| 11 | CON-002 | Separada evidência (flags e `runtime_environment_ttl` existem; `Suspend`/`Resume` são fire-and-forget) de inferência (o runner só os usa para ambientes suspensos). |
| 12 | REQ-001, 4.1 | Erros nomeados da fleeting: `ErrSuspendResumeNotSupported`, `ErrInstanceUnhealthy`. |

Não verificado nesta revisão: cláusula 1.1.8 dos termos de serviço da Magalu, ausência de registro
AAAA nos registries (CON-003) e a busca por projetos existentes (1.1). Permanecem datados em
2026-10-24.

### 0.1 (2026-10-24)

Rascunho inicial.
