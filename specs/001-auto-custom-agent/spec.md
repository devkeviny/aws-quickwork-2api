# Especificação: Agente customizado automático (port kuk-888)

**Branch**: `001-auto-custom-agent`

**Criado**: 2026-12-05

**Status**: Draft

**Input**: Portar a lógica de auto-criação e vinculação de agente customizado do `kuk-888/aws-quick2api` para o nosso fork Go (`devkeviny/aws-quickwork-2api`), para resolver a identidade "AWS Quick" que impede o Opus de assumir papéis (ex.: Sage no Hermes Agent).

## Contexto

Hoje o quickproxy usa o agente default do QuickWork. O README do upstream documenta que o agente default injeta ~60 mil tokens de prompt próprio, e que a identidade "AWS Quick" e as ferramentas embutidas são controladas pelo servidor: texto do chamador não remove essa identidade. O config do container em produção tem `"chat_agent_id": ""` (vazio). Por isso o Opus insiste que é o "AWS Quick" e não assume o papel da Sage.

O `kuk-888/aws-quick2api` (TypeScript, MIT, 96 stars) resolve isso criando e vinculando sozinho um agente customizado por conta, via frames WebSocket nativos do QuickWork, e trocando a ponte de ferramentas para o modo mínimo quando o agente está ativo. O objetivo desta spec é portar essa lógica para o nosso fork Go, mantendo tudo o que o nosso já tem (8 contas, rotação, guardrail, recuperação de tool-call, Dockerfile próprio).

## User Scenarios & Testing

### User Story 1 - Auto-ensure do agente por conta (Priority: P1)

Na primeira chamada de uma conta que ainda não tem agente vinculado, o proxy procura um agente customizado chamado "Coding Assistant" na conta; se não existir, cria e publica um com o template padrão, guarda o ID na conta e usa esse ID como `chat_agent_id` nas chamadas seguintes. Nas próximas chamadas da mesma conta não há custo extra (o ID já está guardado).

**Why this priority**: É o núcleo da feature. Sem o ensure automático, o `chat_agent_id` continua vazio e nada muda.

**Independent Test**: Com uma conta sem agente vinculado, fazer uma chamada de chat. A chamada completa, um agente "Coding Assistant" aparece criado e publicado na conta, e o ID fica persistido. Uma segunda chamada usa o ID guardado sem recriar nada.

**Acceptance Scenarios**:

1. **Given** uma conta sem agente vinculado, **When** chega a primeira chamada de chat, **Then** o proxy lista os agentes, não acha o "Coding Assistant", cria e publica um, persiste o ID e a chamada completa com o agente customizado.
2. **Given** uma conta que já tem o "Coding Assistant", **When** chega uma chamada, **Then** o proxy reutiliza o ID guardado, sem criar outro agente.
3. **Given** a criação do agente falha (ex.: sem permissão ou timeout), **When** chega uma chamada, **Then** o proxy usa o agente default, registra o erro no log e a chamada não quebra.

### User Story 2 - Bridge mínimo com agente ativo (Priority: P1)

Quando há um agente customizado ativo na conta, o proxy troca a ponte de ferramentas para o modo mínimo: sem o bloco verboso anti-recusa e sem injeção no `user_message`. O modelo passa a receber só as definições de ferramentas do chamador, no formato mínimo.

**Why this priority**: Sem o bridge mínimo, o prompt relayed continua poluído e o modelo continua competindo com o texto do proxy. É a segunda metade do conserto.

**Independent Test**: Com o agente customizado ativo, fazer uma chamada com ferramentas declaradas. O `user_message` enviado ao upstream não contém o bloco verboso, e o modelo devolve um `tool_call` válido no protocolo.

**Acceptance Scenarios**:

1. **Given** agente customizado ativo e ferramentas declaradas, **When** o proxy monta o turno, **Then** o `user_message` não contém o bloco anti-recusa verboso.
2. **Given** agente customizado ativo, **When** o modelo devolve uma chamada de ferramenta, **Then** o proxy a converte para `tool_calls` OpenAI normalmente.

### User Story 3 - Configuração e controle (Priority: P2)

O operador controla o comportamento por configuração: liga/desliga o ensure automático (`AUTO_ENSURE_CODING_AGENT`), edita o template do prompt do agente (`CUSTOM_AGENT_PROMPT`), e no WebUI vê os agentes de cada conta, troca, restaura o default ou edita e republica o prompt de um agente existente.

**Why this priority**: Sem controle, não dá para desligar o comportamento nem ajustar o template. Mas não bloqueia o valor principal (US1+US2).

**Independent Test**: Com o toggle desligado, o comportamento é idêntico ao atual (agente default, bridge verboso). Com o toggle ligado e um template customizado, um agente novo é criado com esse template.

**Acceptance Scenarios**:

1. **Given** `AUTO_ENSURE_CODING_AGENT=false`, **When** chega uma chamada, **Then** nenhum agente é criado e o comportamento é o de hoje.
2. **Given** um template customizado configurado, **When** o ensure cria um agente novo, **Then** o agente nasce com esse template.
3. **Given** o WebUI aberto, **When** o operador abre os agentes de uma conta, **Then** vê a lista, pode trocar, restaurar o default ou editar e republicar o prompt.

### User Story 4 - Validação no Hermes (Priority: P1)

Com o agente customizado ativo, o Opus via quickproxy responde a uma chamada estilo Hermes (system prompt da Sage + ferramentas declaradas) sem se identificar como "AWS Quick" e emitindo `tool_call` válido. Este é o gate que decide se o problema no Hermes está resolvido.

**Why this priority**: É a pergunta que motivou a feature. Sem essa validação ao vivo, o port é só teoria.

**Independent Test**: Chamada ao vivo no quickproxy com system prompt da Sage e uma ferramenta declarada. O modelo não alega ser "AWS Quick" e devolve um `tool_call` válido.

**Acceptance Scenarios**:

1. **Given** agente customizado ativo, **When** perguntam "quem é você?" com o system da Sage, **Then** a resposta não diz "AWS Quick" e segue as instruções do chamador.
2. **Given** agente customizado ativo e uma ferramenta declarada, **When** pedem uma ação que exige a ferramenta, **Then** o modelo emite `tool_call` válido no protocolo.

### Edge Cases

- O que acontece quando a conta não tem permissão para criar agente? Fallback para o agente default, com log, sem quebrar a chamada.
- O que acontece quando o upstream demora ou o frame de criação não volta? Timeout (15s, igual ao kuk-888), fallback para o default.
- O que acontece quando já existe um agente customizado com outro nome? O ensure procura pelo nome "Coding Assistant" (e nomes legados); se não achar, cria um novo. Não apaga agentes existentes.
- Como fica a rotação entre as 8 contas? Cada conta tem seu próprio agente; a rotação usa o ID da conta que está atendendo. Não há mistura entre contas.
- O que acontece com sessões já abertas quando o agente é vinculado? Sessões em andamento continuam com o agente anterior; o novo agente vale para as próximas sessões.
- O que acontece se o upstream mudar o protocolo dos frames? O ensure falha com log e o proxy segue com o default (degradação graciosa, não quebra).

## Requirements

### Functional Requirements

- **FR-001**: O proxy DEVE listar os agentes customizados da conta via frame `get_chat_agents` e ler o evento `chat_agents_updated`.
- **FR-002**: O proxy DEVE criar e publicar o agente "Coding Assistant" via `create_agent_draft` → `update_chat_agent_config` → `publish_agent_draft`, com o template configurado.
- **FR-003**: O proxy DEVE persistir o `agent_id` por conta no SQLite, junto às contas existentes.
- **FR-004**: O proxy DEVE usar o `agent_id` guardado como `chat_agent_id` no handshake do upstream (o campo já existe no config).
- **FR-005**: O ensure DEVE ser preguiçoso (lazy): roda na primeira chamada de cada conta após o deploy, com timeout de 15s, e nunca bloqueia a chamada em caso de falha.
- **FR-006**: Com agente customizado ativo, o proxy DEVE usar o bridge mínimo: sem bloco anti-recusa verboso e sem injeção no `user_message`.
- **FR-007**: O operador DEVE poder ligar/desligar o ensure (`AUTO_ENSURE_CODING_AGENT`, default true) e editar o template (`CUSTOM_AGENT_PROMPT`) via env, `config.json` e WebUI.
- **FR-008**: Qualquer falha no ensure DEVE cair para o agente default, com log, sem quebrar a chamada e sem retry em loop na mesma chamada.
- **FR-009**: O WebUI DEVE listar os agentes customizados por conta e permitir trocar, restaurar o default, criar/vincular e editar e republicar o prompt.
- **FR-010**: O código portado DEVE citar a origem (`kuk-888/aws-quick2api`, MIT) no código e no README, com atribuição.
- **FR-011**: A feature DEVE ter testes: unitários dos frames (encode/decode e máquina de estados do ensure) e integração do ensure com um servidor WS mockado.
- **FR-012**: Com o toggle desligado, o comportamento DEVE ser idêntico ao atual (agente default, bridge verboso, sem escrita no tenant).

### Key Entities

- **CustomAgentBinding**: o vínculo entre uma conta e seu agente customizado. Atributos: `account_id`, `agent_id`, `agent_name`, `created_at`, `updated_at`. Um por conta.
- **AgentTemplate**: o modelo do agente criado. Atributos: `name` (default "Coding Assistant"), `description`, `instructions` (default mínimo do kuk-888).
- **EnsureState**: o estado do ensure por conta (nunca tentado, vinculado, falhou com fallback). Não é entidade persistida além do binding e do log.

## Success Criteria

### Measurable Outcomes

- **SC-001**: A primeira chamada de uma conta sem agente cria e publica o "Coding Assistant" e completa a chamada.
- **SC-002**: Após o bind, um probe de identidade ("quem é você?") não recebe "AWS Quick" como resposta.
- **SC-003**: Uma chamada estilo Hermes (system da Sage + ferramenta declarada) retorna `tool_call` válido e sem alegação "AWS Quick".
- **SC-004**: Com o toggle desligado, o comportamento é idêntico ao anterior (default agent, sem criação de agente).
- **SC-005**: Cada uma das 8 contas ganha seu próprio agente; a rotação não mistura IDs entre contas.

## Assumptions

- O protocolo WebSocket do QuickWork é o mesmo que o proxy já fala; os 4 frames (`get_chat_agents`, `create_agent_draft`, `update_chat_agent_config`, `publish_agent_draft`) são os documentados pelo kuk-888 e valem para o nosso backend.
- O agente é por conta (tenant); o ensure roda por conta, não global.
- O template default é o mínimo do kuk-888; as instruções do papel (ex.: Sage) continuam vindo do chamador, via relay.
- O filtro de conteúdo do upstream continua existindo; o agente customizado não o remove.
- O fork mantém suas divergências atuais (Dockerfile próprio, WebUI default off, guardrail e toolbridge fixes).

## Open Questions (clarify)

- **Q1**: O template do agente customizado deve ser o mínimo do kuk-888 ou um template orientado à Sage? Proposta: mínimo do kuk-888 como default; as instruções do papel vêm do chamador.
- **Q2**: O ensure deve rodar para as 8 contas já logadas na primeira chamada após o deploy (lazy), ou só para contas novas? Proposta: lazy, na primeira chamada de cada conta após o deploy.
- **Q3**: Se a criação falhar, o proxy tenta de novo a cada chamada ou marca a conta e segue com o default? Proposta: fallback para o default com log e nova tentativa na próxima chamada, sem bloquear.
