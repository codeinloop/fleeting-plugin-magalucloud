# Discovery E: semântica do erro de `Heartbeat` (QST-016)

Consulta: 2026-10-25. Fontes lidas (somente leitura, nenhum build executado):

| Repositório | Ref lida | Observação |
|---|---|---|
| `gitlab.com/gitlab-org/fleeting/fleeting` | `aac25dbc` (main, 2026-10-22) | clone em `<scratchpad>/src/fleeting` |
| `gitlab.com/gitlab-org/fleeting/taskscaler` | `7db01026` (main, 2026-10-23) | clone raso em `<scratchpad>/src/taskscaler` |
| `gitlab.com/gitlab-org/gitlab-runner` | `833abf92` (main, 2026-10-23) | clone raso e esparso (`executors/internal/autoscaler/`, `helpers/featureflags/`, `common/config.go`) |
| Versões fixadas no `go.mod` do runner | taskscaler `1f87885729aa`, fleeting `6ed75a33d303` | conferidas via `/-/raw/<ref>/`: mesma lógica (ver FACT-E12) |
| `resenje.org/singleflight` v0.4.3 | tag `v0.4.3` (github.com/janos/singleflight) | usado pelo taskscaler no heartbeat |

```
QST-016
Resposta: Não. O runner não distingue `ErrInstanceUnhealthy` de nenhum outro erro: a identidade se perde na fronteira gRPC, ninguém no taskscaler ou no runner testa `errors.Is(err, provider.ErrInstanceUnhealthy)`, e qualquer erro de `Heartbeat` (inclusive um 503 transitório da API) incrementa o mesmo contador `ConsecutiveFailureCount`; ao atingir `failure_threshold` (padrão 3) a instância passa a ser "unhealthy" e é marcada para remoção (`Decrease`) na próxima avaliação de scale-down em que estiver sem slots ocupados, a menos que um heartbeat bem-sucedido zere o contador antes.
Evidência: fleeting internal/plugin/instance_group_server.go:134-135 · "return empty, s.Impl.Heartbeat(ctx, req.Instance)" · 2026-10-25
Evidência: fleeting internal/plugin/instance_group_client.go:134-147 · "// an unimplemented Heartbeat() is a no-op / s, ok := status.FromError(err) / if ok && s.Code() == codes.Unimplemented { return nil } / return err" · 2026-10-25
Evidência: taskscaler internal/instance.go:255-256, 267-273 · "if err := inst.instance.Heartbeat(ctx); err != nil { return nil, fmt.Errorf(\"instance heartbeat: %w\", err) } ... if err == nil { inst.HealthSuccess() } else if err != context.Canceled { ... inst.HealthFailure() }" · 2026-10-25
Evidência: taskscaler internal/instance.go:324-325, 848-850 · "return inst.state.ConsecutiveFailureCount >= inst.state.FailureThreshold" / "if inst.unhealthy() { inst.remove(ErrInstanceUnhealthy); return true }" · 2026-10-25
Evidência: gitlab-runner executors/internal/autoscaler/provider.go:216, 225-227 · "taskscaler.WithFailureThreshold(config.Autoscaler.FailureThreshold)" / "if config.IsFeatureFlagOn(featureflags.UseFleetingAcquireHeartbeats) { options = append(options, taskscaler.WithHeartbeatFunc(instanceHeartbeat(config))) }" · 2026-10-25
Inferência (se houver): [INFERÊNCIA] Com a FF ligada, uma rajada de erros transitórios da API Magalu em `Heartbeat` pode, sim, levar à substituição de uma VM saudável: bastam `failure_threshold` falhas seguidas sem sucesso intercalado. Como o heartbeat roda a cada tentativa de `Acquire` (que reitera a cada 2 s, padrão) além do laço de 5 min, três 503 em ~6 s com jobs na fila bastam no padrão. O plugin não tem como sinalizar "erro transitório, não conte" pelo contrato atual; a mitigação tem de ser local (retry curto + timeout próprio dentro de `Heartbeat`, ou devolver `nil` quando o erro é do lado da API e não da VM).
Impacto na spec: REQ-008, AC-010, D-007, 4.2 (linha "State Erro, Desligado ou Suspenso..."), tabela de casos de borda ("VM desligada manualmente no console"), DOC-001 (README: `failure_threshold`)
```

## Fatos de suporte

**FACT-E1 — O erro atravessa o gRPC como texto, sem código nem detalhe.**
O servidor devolve o `error` do plugin direto ao grpc-go, sem `status.New(...)` nem `WithDetails` (compare com `Suspend`/`Resume`, que anexam detalhes).
- fleeting internal/plugin/instance_group_server.go:134-136 · `func (s *instanceGroupGRPCServer) Heartbeat(...) (*proto.Empty, error) { return empty, s.Impl.Heartbeat(ctx, req.Instance) }` · 2026-10-25
- fleeting internal/plugin/instance_group_server.go:143 (contraste, `Suspend`) · `st, detErr := status.New(codes.Unknown, err.Error()).WithDetails(&proto.SuspendResponse{Succeeded: succeeded})` · 2026-10-25
- [INFERÊNCIA, comportamento conhecido do grpc-go] um `error` comum que não é `*status.Status` vira `codes.Unknown` com a mensagem `err.Error()`; a cadeia `%w` não sobrevive.

**FACT-E2 — O cliente só trata `Unimplemented`; não há mapeamento de volta para `ErrInstanceUnhealthy`.**
- fleeting internal/plugin/instance_group_client.go:134-147 · `_, err := c.client.Heartbeat(ctx, ...) ... if ok && s.Code() == codes.Unimplemented { return nil } ... return err` · 2026-10-25
- Busca por `ErrInstanceUnhealthy` nos três repositórios: só a declaração em fleeting provider/interface.go:166 (`ErrInstanceUnhealthy = errors.New("instance is unhealthy")`) e uma variável **homônima e distinta** do próprio taskscaler, internal/instance.go:128, usada apenas como *motivo de remoção* (instance.go:849). Nenhum `errors.Is` sobre ela. · 2026-10-25
- O contrato do provider só diz "retorna erro": fleeting provider/interface.go:31-33 · `// Heartbeat returns an error if there has been an issue detected with a given instance.` · 2026-10-25

**FACT-E3 — O único chamador de `Heartbeat` do plugin é o taskscaler, e só com `heartbeatFn` configurado.**
- fleeting instance.go:165-166 · `func (i *instance) Heartbeat(ctx context.Context) error { return i.provisioner.group.Heartbeat(ctx, i.id) }` · 2026-10-25
- taskscaler internal/instance.go:219-222 · `func (inst *Instance) Heartbeat(ctx context.Context) (error, bool) { if inst.heartbeatFn == nil { return nil, true }` · 2026-10-25
- gitlab-runner executors/internal/autoscaler/provider.go:225-227 (citado acima): `heartbeatFn` só é passado com `FF_USE_FLEETING_ACQUIRE_HEARTBEATS`.
- gitlab-runner helpers/featureflags/flags.go:410-413 · `Name: UseFleetingAcquireHeartbeats, DefaultValue: false, ... "When enabled, fleeting instance connectivity is checked before a job is assigned to an instance."` · 2026-10-25
- Consequência: com a FF desligada (padrão), o `Heartbeat` do plugin **nunca é chamado** e uma VM desligada não é detectada por esse caminho. Confirma a ressalva já presente em REQ-008/AC-010. (Escopo: busca no runner limitada às pastas do clone esparso.)

**FACT-E4 — Um heartbeat "do taskscaler" é: plugin `Heartbeat` → `ConnectInfo` → SSH `exit 0`. Falha em qualquer etapa conta igual.**
- taskscaler internal/instance.go:255-264 · `if err := inst.instance.Heartbeat(ctx); err != nil {...} info, err := inst.ConnectInfo(ctx); if err != nil { return nil, fmt.Errorf("connect info: %w", err) } return nil, inst.heartbeatFn(ctx, info)` · 2026-10-25
- gitlab-runner executors/internal/autoscaler/provider.go:477-492 · `return connector.Run(ctx, info, connector.ConnectorOptions{ RunOptions: connector.RunOptions{ Command: "exit 0" }, ...})` · 2026-10-25

**FACT-E5 — Regra de contagem: sucesso zera; qualquer erro soma 1, exceto `context.Canceled` exato.**
- taskscaler internal/instance.go:267-273 (citado acima). A comparação é `err != context.Canceled` (igualdade, não `errors.Is`).
- taskscaler internal/instance.go:908-929 · `HealthSuccess: inst.state.ConsecutiveFailureCount = 0` / `HealthFailure: inst.state.ConsecutiveFailureCount++` · 2026-10-25
- singleflight v0.4.3 singleflight.go:104-110 · `select { case <-c.done: ... err = c.err ... case <-ctx.Done(): err = ctx.Err()` · 2026-10-25
- [INFERÊNCIA] Só o cancelamento do chamador gera `context.Canceled` puro (não conta). `context.DeadlineExceeded` do chamador conta como falha. Um 503 do plugin chega embrulhado (`instance heartbeat: rpc error: code = Unknown desc = ...`) e conta como falha.

**FACT-E6 — Limiar: `failure_threshold` do `[runners.autoscaler]`, padrão 3.**
- gitlab-runner common/config.go:387 · `FailureThreshold int \`toml:"failure_threshold,omitempty" ...\`` · 2026-10-25
- taskscaler options.go:27-29 · `DefaultFailureThreshold = 3` · 2026-10-25
- taskscaler options.go:330-341 · `// WithFailureThreshold sets the maximum number of consecutive health failures before an instance is replaced. ... if t > 0 { o.failureThreshold = t } else { ...using default instead` · 2026-10-25

**FACT-E7 — Quando o heartbeat roda (frequência e política).**
- Uma vez, bloqueante, quando a instância fica pronta; depois a cada 5 min: taskscaler internal/instance.go:123 · `heartbeatInterval = 5 * time.Minute`; instance.go:771-790 · `// block for initial heartbeat / inst.Heartbeat(ctx) ... case <-ticker.C: inst.Heartbeat(ctx)` · 2026-10-25
- Em toda tentativa de `Acquire`, para cada instância candidata: taskscaler taskscaler.go:503-507 · `for _, instance := range ts.instances.List() { if !instance.AcquireHeartbeat(ctx) { continue }` · 2026-10-25. Se nenhuma serve, o laço espera `acquireDelay` e tenta de novo (taskscaler.go:482-492; options.go:33 `DefaultAcquireDelay = 2 * time.Second`).
- Só roda se a instância puder aceitar job (`canAcquire`: não está em remoção, está pronta, tem slot livre). Instância com todos os slots ocupados não recebe heartbeat: taskscaler internal/instance.go:224-236, 281-294 · 2026-10-25
- Chamadas simultâneas para a mesma instância são deduplicadas por `singleflight` com a chave = ID: instance.go:247 · `inst.flight.Do(ctx, inst.ID(), ...)` · 2026-10-25
- [INFERÊNCIA] Não há retry: cada falha é contada uma vez e a "nova tentativa" é apenas a próxima rodada (próximo `Acquire` em ~2 s ou próximo tique de 5 min). Um heartbeat bem-sucedido em qualquer momento zera o contador.

**FACT-E8 — Não há timeout específico em volta de `Heartbeat`.**
- Contexto do laço: `inst.WithContext(context.Background())` (instance.go:758), cancelado só quando a instância é removida. · 2026-10-25
- Contexto do `Acquire`: o do job, com `acqTimeout` padrão 15 min: gitlab-runner executors/internal/autoscaler/executor.go:49-54 · `acqTimeout := 15 * time.Minute ... ctx, cancel := context.WithTimeout(options.Context, acqTimeout)` · 2026-10-25
- Nenhum `WithTimeout`/retry no caminho gRPC da fleeting (busca em internal/plugin/*.go e instance.go sem ocorrências). · 2026-10-25
- [INFERÊNCIA] Um `Heartbeat` do plugin que trava (API lenta) prende a aquisição daquela instância até 15 min no caminho de `Acquire`, ou indefinidamente no laço de 5 min. O plugin deve impor o próprio timeout.

**FACT-E9 — "Unhealthy" tira a capacidade da instância do cálculo e provoca reposição.**
- taskscaler internal/list.go:73-77 · `if instance.IsReady() { switch { case instance.Unhealthy(): s.Unhealthy += capacity` · 2026-10-25
- taskscaler taskscaler.go:696-699 · `// we treat acquired, unhealthy and reservations also as unavailable. ... unavailable := slots.Unavailable + slots.Acquired + slots.Unhealthy + reservations` · 2026-10-25
- [INFERÊNCIA] Capacidade unhealthy contada como indisponível faz o scaler pedir instâncias novas (`Increase`) antes mesmo de remover a doente.

**FACT-E10 — Remoção da instância unhealthy: só via `RemoveIfExpired`, no scale-down, e só sem slots ocupados.**
- taskscaler internal/instance.go:838-850 · `// don't expire acquired or suspended instances / if len(inst.state.Slots) > 0 { return false } ... if inst.unhealthy() { inst.remove(ErrInstanceUnhealthy); return true }` · 2026-10-25
- Chamadores: taskscaler.go:969-976 (scale-down: `for _, instance := range ts.instances.List() { if n == 0 { break } if instance.RemoveIfExpired(active.IdleTime) { n++ } }`) e taskscaler.go:411 (shutdown com `delete_instances_on_shutdown`). · 2026-10-25
- A remoção ignora `idle_time`: o teste de unhealthy vem antes do teste de ociosidade (instance.go:848-863).
- [INFERÊNCIA] A remoção não é imediata ao atingir o limiar: depende de o scaler decidir reduzir (`n < 0`) e de o laço alcançar essa instância antes de `n` zerar. Em geral isso acontece logo depois que a substituta sobe e sobra capacidade. Enquanto não é removida, a instância continua recebendo heartbeats; um sucesso a "cura" (contador volta a 0).

**FACT-E11 — `remove` → `Delete()` da fleeting → `Decrease` do plugin.**
- taskscaler internal/instance.go:879-888 · `inst.logger.Info("instance marked for removal", "reason", reason); inst.instance.Delete(); inst.state.Removing = true` · 2026-10-25
- fleeting instance.go:113-117 · `func (i *instance) Delete() { ... i.removing = true }` · 2026-10-25
- fleeting provisioner.go:407-416 · `if inst.removing && time.Since(inst.deletedAt) > a.opts.deletionRetryInterval { deletion = append(deletion, inst.ID()) } ... succeeded, err := a.group.Decrease(ctx, deletion)` · 2026-10-25
- Resposta à pergunta 2: sim, ao atingir o limiar (e no scale-down seguinte) o runner chama `Decrease` para aquela VM, com retry por `deletion_retry_interval`.

**FACT-E12 — As versões fixadas pelo runner têm a mesma lógica.**
- gitlab-runner go.mod:78, 82 · `gitlab.com/gitlab-org/fleeting/fleeting v0.0.0-20260915191451-6ed75a33d303` / `gitlab.com/gitlab-org/fleeting/taskscaler v0.0.0-20260908152840-1f87885729aa` · 2026-10-25
- taskscaler@1f87885729aa internal/instance.go: linhas 109 (`heartbeatInterval = 5 * time.Minute`), 225 (`inst.instance.Heartbeat(ctx)`), 239-242 (`err != context.Canceled` → `inst.HealthFailure()`), 295 (`ConsecutiveFailureCount >= ...FailureThreshold`), 699 (`inst.remove(ErrInstanceUnhealthy)`). fleeting@6ed75a33d303 instance_group_client.go:142 (só `codes.Unimplemented`). · 2026-10-25

## Respostas diretas às três perguntas

1. **Identidade do erro no gRPC:** não sobrevive. O servidor não converte para status com código ou detalhe; o cliente só reconhece `codes.Unimplemented` (tratado como sucesso). Não há código nem detalhe que mapeie de volta para `ErrInstanceUnhealthy` (FACT-E1, E2).
2. **Quem chama e com qual política:** o taskscaler, só com `FF_USE_FLEETING_ACQUIRE_HEARTBEATS=true`, no início da instância, a cada 5 min e a cada tentativa de `Acquire`. **Qualquer** erro conta para `failure_threshold` (padrão 3), não só o "unhealthy". Atingido o limiar, a capacidade sai do cálculo, uma substituta é pedida e, no scale-down seguinte com a instância sem slots ocupados, ela é removida via `Decrease` (FACT-E3 a E7, E9 a E11).
3. **Timeout/retry no runner:** nenhum específico. Herda o contexto do `Acquire` (15 min padrão) ou um contexto sem prazo no laço periódico. Não há retry, só a próxima rodada (FACT-E7, E8).

## Implicações para a spec (para o Arquiteto decidir; Discovery não decide)

- REQ-008 diz "retornar `ErrInstanceUnhealthy`", mas o embrulho é só cosmético para o runner: só a mensagem chega. O que importa é `err != nil` versus `nil`.
- Risco para REQ-008/AC-010: com a FF ligada, um erro transitório da API Magalu (503, timeout, 429) devolvido como erro por `Heartbeat` conta como falha de saúde, igual a VM desligada. Opções a considerar: devolver `nil` em erro de API/transporte (com log `warn`) e erro só com evidência positiva de VM doente (coerente com o espírito de D-039, "ação destrutiva exige evidência positiva"); retry curto interno; timeout próprio bem abaixo de 2 s × N.
- AC-010: "apagada após `failure_threshold`" é aproximado. A remoção ocorre no scale-down seguinte ao limiar, com a VM sem slots ocupados. O teste de M2 deve esperar por isso e não por um `Decrease` imediato.
- Nota: falha do SSH `exit 0` (heartbeatFn) e de `ConnectInfo` também contam; não é só o `Heartbeat` do plugin.
