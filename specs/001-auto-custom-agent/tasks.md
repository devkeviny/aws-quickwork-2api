# Tasks: Agente customizado automático (port kuk-888)

**Input**: `specs/001-auto-custom-agent/spec.md` e `specs/001-auto-custom-agent/plan.md`

**Prerequisites**: plan.md, spec.md

**Tests**: Incluídos (a spec exige testes de frames e do ensure com WS mockado).

**Organization**: Tarefas agrupadas por user story. `[P]` = pode rodar em paralelo (arquivos diferentes, sem dependência). `[Story]` = a user story (US1–US4).

## Phase 1: Setup

**Purpose**: Estrutura e atribuição

- [ ] T001 Criar `specs/001-auto-custom-agent/` com `spec.md`, `plan.md`, `tasks.md` (este arquivo)
- [ ] T002 [P] Confirmar versão do Go e build atual (`go build ./...`, `go vet ./...`, `go test ./...` verde antes de mexer)
- [ ] T003 [P] Registrar atribuição MIT ao `kuk-888/aws-quick2api` no `README.md` e no cabeçalho do novo `internal/proxy/agent.go`

## Phase 2: Foundational (pré-requisito de todas as stories)

**Purpose**: Frames WS de agente + persistência + config. Nenhuma user story começa antes desta fase.

- [ ] T004 Implementar os tipos de frame de agente em `internal/proxy/wire.go`: `get_chat_agents`, `create_agent_draft`, `update_chat_agent_config`, `publish_agent_draft`, e os eventos `chat_agents_updated` e `agent_draft_created`
- [ ] T005 [P] Implementar a normalização do ID do agente (ARN → ID curto, após a última `/`) em `internal/proxy/agent.go`
- [ ] T006 [P] Criar a tabela `account_agents` (`account_id`, `agent_id`, `agent_name`, `created_at`, `updated_at`) com migração em `internal/store/store.go`
- [ ] T007 [P] Adicionar os campos de config em `internal/config/config.go`: `auto_ensure_coding_agent` (default true), `custom_agent_prompt` (default template mínimo), e expor no `internal/admin/settings.go`
- [ ] T008 Testes unitários dos frames (encode/decode) e da normalização de ID em `internal/proxy/agent_test.go` (devem falhar antes, passar depois)

**Checkpoint**: Frames, persistência e config prontos; nenhuma chamada de chat muda ainda.

## Phase 3: User Story 1 - Auto-ensure do agente por conta (Priority: P1) 🎯 MVP

**Goal**: Na primeira chamada de uma conta sem agente, listar/criar/publicar o "Coding Assistant", persistir o ID e usá-lo como `chat_agent_id`.

**Independent Test**: Conta sem agente → 1ª chamada cria e publica o agente e completa; 2ª chamada reutiliza o ID sem recriar.

- [ ] T009 [US1] Implementar `listChatAgents` em `internal/proxy/agent.go` (envia `get_chat_agents`, lê `chat_agents_updated`, retorna a lista com `agentId`, `name`, `isSystem`)
- [ ] T010 [US1] Implementar `createAndPublishCodingAgent` em `internal/proxy/agent.go` (sequência `create_agent_draft` → `update_chat_agent_config` → `publish_agent_draft`, com o template configurado)
- [ ] T011 [US1] Implementar `ensureCodingAgent` em `internal/proxy/agent.go` (lazy por conta: procura "Coding Assistant" ou nomes legados, cria se não achar, persiste o ID, timeout 15s, fallback para default com log em qualquer falha)
- [ ] T012 [US1] Integrar o ensure no fluxo de chamada em `internal/proxy/server.go` e `internal/proxy/upstream.go` (antes da 1ª sessão da conta; o `chat_agent_id` do handshake passa a vir do vínculo da conta, com o global como override)
- [ ] T013 [US1] Teste de integração do ensure com servidor WS mockado em `internal/proxy/agent_test.go` (achou / não achou e criou / falhou e caiu para o default / timeout)
- [ ] T014 [US1] Verificar `go vet` + `go test ./...` verdes

**Checkpoint**: US1 funcional e testável sozinha (o agente é criado e vinculado; o chat usa o agente customizado).

## Phase 4: User Story 2 - Bridge mínimo com agente ativo (Priority: P1)

**Goal**: Com agente customizado ativo, o `user_message` sai limpo (sem bloco verboso) e o `tool_call` continua funcionando.

**Independent Test**: Chamada com ferramentas e agente ativo → `user_message` sem o bloco anti-recusa; o modelo devolve `tool_call` válido.

- [ ] T015 [US2] Condicionar o bloco verboso/guardrail em `internal/proxy/toolbridge.go` (quando a sessão usa agente customizado, pular o bloco anti-recusa e a injeção no `user_message`; quando usa o default, manter o comportamento atual)
- [ ] T016 [US2] Marcar na sessão qual agente está em uso em `internal/proxy/session.go` (para o bridge decidir)
- [ ] T017 [US2] Teste de tool call com agente ativo (mock ou ao vivo): `tool_call` válido no protocolo, sem o bloco verboso no `user_message`
- [ ] T018 [US2] Rodar os testes existentes de toolbridge (`toolbridge_leak_test.go`, `toolbridge_recovery_test.go`) e garantir que nada regrediu

**Checkpoint**: US1 + US2 funcionam juntas (agente criado e bridge limpo).

## Phase 5: User Story 3 - Configuração e controle (Priority: P2)

**Goal**: Toggle, template e WebUI por conta.

**Independent Test**: Toggle off = comportamento atual; template customizado = agente novo nasce com ele; WebUI lista/troca/restaura/edita.

- [ ] T019 [US3] Ligar o toggle e o template no `config.json` e nas envs (`AUTO_ENSURE_CODING_AGENT`, `CUSTOM_AGENT_PROMPT`) em `internal/config/config.go`
- [ ] T020 [US3] WebUI: listar os agentes customizados por conta, trocar o vínculo, restaurar o default e criar/vincular em `internal/admin/settings.go` (e onde o WebUI expõe as rotas)
- [ ] T021 [US3] WebUI: editar e republicar o prompt de um agente existente (hot-publish, sem restart)
- [ ] T022 [US3] Teste: toggle off → nenhuma criação de agente e comportamento idêntico ao anterior

**Checkpoint**: US1, US2 e US3 funcionam (o operador controla tudo sem tocar no código).

## Phase 6: User Story 4 - Validação no Hermes (Priority: P1)

**Goal**: Provar ao vivo que o problema no Hermes acabou (ou registrar o que falta).

**Independent Test**: Chamada ao vivo no quickproxy com system da Sage + ferramenta declarada.

- [ ] T023 [US4] Build + push para o fork (cartão de aprovação) e deploy no Coolify (redeploy do serviço quickproxy, com aprovação)
- [ ] T024 [US4] Verificação ao vivo: `GET /v1/models` 200; 1ª chamada numa conta sem agente cria o "Coding Assistant"; probe "quem é você?" não responde "AWS Quick"
- [ ] T025 [US4] Chamada estilo Hermes ao vivo (system da Sage + ferramenta declarada): o modelo emite `tool_call` válido e não alega ser "AWS Quick"
- [ ] T026 [US4] Decisão go/no-go registrada: se reprovar, documentar o que falta (ex.: instruções do chamador no turno do usuário, filtro de conteúdo) em vez de declarar pronto

**Checkpoint**: A feature só é considerada pronta se US4 passar. Se reprovar, o plano volta com o diagnóstico.

## Phase 7: Polish & Cross-Cutting Concerns

**Purpose**: Documentação e rollout para as 8 contas

- [ ] T027 [P] Atualizar o `README.md` (documentar `chat_agent_id`, o ensure, o toggle e o template, com atribuição ao kuk-888)
- [ ] T028 [P] Atualizar o `CHANGELOG.md` com a feature
- [ ] T029 Verificação final ao vivo nas 8 contas (cada uma ganha seu agente no lazy; rotação sem mistura de IDs)
- [ ] T030 Rodar `go vet` + `go test ./...` finais e revisar o diff antes do push final

## Dependencies & Execution Order

- **Setup (Phase 1)**: Sem dependências, pode começar agora.
- **Foundational (Phase 2)**: Depende do Setup. BLOQUEIA todas as user stories.
- **User Stories**: US1 (Phase 3) → US2 (Phase 4) → US3 (Phase 5) → US4 (Phase 6). US1 e US2 são P1 e formam o MVP; US3 é P2; US4 é o gate ao vivo e depende de US1+US2.
- **Polish (Phase 7)**: Depende de US4 (só documenta e faz rollout do que passou no gate).

### Parallel Opportunities

- T002 e T003 (Setup) em paralelo.
- T005, T006, T007 (Foundational) em paralelo (arquivos diferentes).
- T027 e T028 (Polish) em paralelo.

## Implementation Strategy

### MVP First (US1 + US2)

1. Phase 1 (Setup) + Phase 2 (Foundational).
2. Phase 3 (US1) → testar sozinha → Phase 4 (US2) → testar.
3. **STOP and VALIDATE**: US1+US2 ao vivo numa conta antes de US3/US4.

### Incremental Delivery

1. Setup + Foundational → base pronta.
2. US1 → agente criado e vinculado.
3. US2 → bridge limpo.
4. US3 → controle pelo operador.
5. US4 → gate no Hermes (go/no-go).
6. Phase 7 → docs e rollout nas 8 contas.

## Notes

- `[P]` = arquivos diferentes, sem dependência.
- Cada user story é testável sozinha; o gate US4 decide se a feature está pronta.
- Commit após cada tarefa ou grupo lógico.
- Nenhum push/deploy sem o cartão de aprovação dele (regra do projeto).
- Não inventar: os frames e payloads estão no plan.md, mapeados do código do kuk-888; qualquer divergência encontrada na implementação volta para o spec.
