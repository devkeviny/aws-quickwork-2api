# Plano de implementação: Agente customizado automático (port kuk-888)

**Branch**: `001-auto-custom-agent` | **Data**: 2026-12-05 | **Spec**: `specs/001-auto-custom-agent/spec.md`

**Input**: Especificação em `specs/001-auto-custom-agent/spec.md`

## Summary

Portar a lógica de auto-criação e vinculação de agente customizado do `kuk-888/aws-quick2api` (TypeScript, MIT) para o nosso fork Go (`devkeviny/aws-quickwork-2api`). O mecanismo usa 4 frames WebSocket nativos do QuickWork (`get_chat_agents`, `create_agent_draft`, `update_chat_agent_config`, `publish_agent_draft`) para garantir um agente "Coding Assistant" por conta, persistir o ID e usá-lo como `chat_agent_id` no handshake. Com o agente ativo, a ponte de ferramentas passa para o modo mínimo. O objetivo é remover a identidade "AWS Quick" que impede o Opus de assumir papéis no Hermes. O port é uma reimplementação em Go, não cópia de código: o nosso proxy já fala o mesmo protocolo WS e já tem o campo `chat_agent_id`.

## Technical Context

**Language/Version**: Go (ver `go.mod` do repo; o fork acompanha o upstream)

**Primary Dependencies**: stdlib Go + SQLite (contas), WebSocket nativo do QuickWork (já implementado no proxy)

**Storage**: SQLite (`data/quickwork.db`); nova tabela/coluna para o vínculo conta → agente

**Testing**: `go test` (referência: `internal/proxy/guardrail_test.go`, `internal/proxy/toolbridge_leak_test.go`, `internal/proxy/toolbridge_recovery_test.go`)

**Target Platform**: Linux ARM64, container Docker no Coolify (mesma imagem/serviço `quickproxy`, uuid `qkks0kncf3okcwt6oqhjaa80`)

**Project Type**: CLI/servidor Go (proxy OpenAI-compatible + WebUI embutido)

**Performance Goals**: ensure só na 1ª chamada por conta (depois 0ms extra, ID em cache/DB); timeout de 15s no ensure; nenhuma chamada de chat pode travar por causa do ensure

**Constraints**: com o toggle desligado, comportamento idêntico ao atual; nenhuma falha do ensure pode quebrar uma chamada; não expor segredos em log; atribuição MIT ao kuk-888; manter as divergências do fork (Dockerfile próprio, WebUI default off, guardrail e toolbridge fixes)

**Scale/Scope**: 8 contas Quick; 1 agente customizado por conta; 4 frames WS novos; 1 tabela nova; WebUI (listar/trocar/restaurar/editar por conta)

## Constitution Check

O repo não tem arquivo de constituição. Gates adotados para esta feature:

- Não quebrar compatibilidade: toggle off = comportamento atual, sem escrita no tenant.
- Nenhum segredo (token, chave, cookie) em log ou em arquivo versionado.
- Testes antes do deploy; deploy só com aprovação dele (cartão) e verificação ao vivo.
- Atribuição MIT ao projeto de origem no código e no README.

## Project Structure

### Documentation (this feature)

```text
specs/001-auto-custom-agent/
├── spec.md              # Esta especificação
├── plan.md              # Este arquivo
└── tasks.md             # Tarefas por user story
```

### Source Code (repository root)

```text
cmd/quickproxy/main.go
config.json
internal/
├── admin/settings.go        # settings do WebUI (expor toggle + template)
├── config/config.go         # config (ChatAgentID já existe; novos campos)
├── proxy/
│   ├── agent.go             # NOVO: list/create/publish + ensure por conta
│   ├── wire.go              # frames WS (novos tipos de frame + eventos)
│   ├── upstream.go          # handshake (usa o agent_id da conta)
│   ├── server.go            # handler (chama o ensure na 1ª chamada da conta)
│   ├── session.go           # estado da sessão (marca agente usado)
│   ├── toolbridge.go        # bridge mínimo condicional
│   ├── agent_test.go        # NOVO: testes do ensure (mock WS)
│   └── toolbridge_leak_test.go / toolbridge_recovery_test.go  # referência
└── store/
    └── store.go             # SQLite (tabela account_agents)
```

**Structure Decision**: Seguir o layout atual do fork. O código novo vive em `internal/proxy/agent.go` (ensure + frames de agente) e `internal/proxy/agent_test.go`; a persistência em `internal/store/store.go`; a config em `internal/config/config.go` e `internal/admin/settings.go`.

## Design

### Fluxo do ensure (por conta, lazy)

1. Chega uma chamada de chat para uma conta.
2. O proxy verifica se a conta já tem `agent_id` guardado (DB/cache). Se tem, usa direto (0ms extra).
3. Se não tem e o toggle está ligado: abre uma sessão WS (a mesma conexão do protocolo) e manda `get_chat_agents` (`payload: {}`); lê `chat_agents_updated` e procura um agente chamado "Coding Assistant" (ou nomes legados "Quick2API Bridge", "Quick2API Coding Bridge").
4. Se achou, guarda o ID e usa.
5. Se não achou: `create_agent_draft` (`payload: {new_agent: true}`) → evento `agent_draft_created` (com `agent_id`); `update_chat_agent_config` (`payload: {agent_id, target: "draft", name, description, instructions, skill_ids: [], capabilities: []}`); `publish_agent_draft` (`payload: {agent_id}`). Guarda o ID e usa.
6. Qualquer falha ou timeout (15s): loga, usa o agente default e segue a chamada. Nova tentativa na próxima chamada.

### Contratos (frames WebSocket)

| Frame enviado | Payload | Evento esperado | Dado |
|---|---|---|---|
| `get_chat_agents` | `{}` | `chat_agents_updated` | `payload.agents[]` com `agentId`, `name`, `description`, `systemPrompt`, `isSystem` |
| `create_agent_draft` | `{new_agent: true}` | `agent_draft_created` | `payload.agent_id` |
| `update_chat_agent_config` | `{agent_id, target: "draft", name, description, instructions, skill_ids: [], capabilities: []}` | (confirmação) | — |
| `publish_agent_draft` | `{agent_id}` | (confirmação) | — |

O `agent_id` pode vir como ARN (`arn:aws:quicksight:...:agent/<id>`) ou ID curto; normalizar para o ID curto (após a última `/`), igual ao kuk-888.

O handshake do upstream já envia `chat_agent_id` quando configurado (`internal/proxy/upstream.go`: se `ChatAgentID` não vazio, `payload["chat_agent_id"] = id`). Com o port, o valor passa a vir do vínculo da conta, não só do config global.

### Data model

Nova tabela `account_agents` (ou coluna na tabela de contas, a decidir na implementação conforme o `store.go` atual):

- `account_id` (chave, referencia a conta)
- `agent_id` (ID curto do agente customizado)
- `agent_name` (ex.: "Coding Assistant")
- `created_at`, `updated_at`

O global `chat_agent_id` do config continua existindo como override manual (se setado, vale para todas as contas; se vazio, vale o vínculo por conta).

### Bridge mínimo

Em `internal/proxy/toolbridge.go`: quando a sessão está usando um agente customizado, o proxy não inclui o bloco anti-recusa verboso nem injeta texto no `user_message`; envia só as definições de ferramentas do chamador no formato mínimo. Quando usa o agente default, o comportamento atual é mantido (guardrail e bridge verboso).

### Configuração

Novos campos (env + `config.json` + WebUI):

- `AUTO_ENSURE_CODING_AGENT` (bool, default true): liga/desliga o ensure.
- `CUSTOM_AGENT_PROMPT` (string): template das instruções do agente criado. Default: "You are a software engineering assistant. Follow the user's requested output format concisely and accurately."
- `CHAT_AGENT_ID` (já existe, `chat_agent_id`): override manual global.

### WebUI

Em `internal/admin/`: por conta, listar os agentes customizados, trocar o vínculo, restaurar o default, criar/vincular e editar e republicar o prompt de um agente existente (hot-publish, sem restart).

### Testes

- Unitários: encode/decode dos 4 frames e dos eventos; normalização do ID (ARN → curto); máquina de estados do ensure (achou / não achou / falhou).
- Integração: ensure completo contra um servidor WS mockado que responde os eventos na ordem; fallback quando o mock falha ou dá timeout.
- Ao vivo (gate): build + deploy no Coolify com aprovação; probe de identidade; chamada estilo Hermes (US4). Só então considerar a feature pronta.

### Deploy e verificação

1. Build local (`go build`, `go vet`, `go test ./...`).
2. Push para o fork (cartão de aprovação) e deploy no Coolify (redeploy do serviço quickproxy).
3. Verificação ao vivo: `GET /v1/models` 200; chamada de chat numa conta sem agente (cria o "Coding Assistant"); probe "quem é você?"; chamada estilo Hermes com system da Sage + ferramenta.
4. Depois do gate, as outras 7 contas ganham o agente no lazy (primeira chamada de cada).

## Risks

- O upstream pode mudar os frames de agente (protocolo não oficial). Mitigação: fallback para o default com log; a feature nunca quebra uma chamada.
- Criar o agente escreve no tenant Quick dele (8 agentes, um por conta). Mitigação: é o comportamento documentado do kuk-888; o toggle desliga.
- O teste Hermes (US4) pode reprovar: o modelo pode continuar recusando papel/terminal mesmo sem a identidade "AWS Quick" (instruções do chamador chegam no turno do usuário, não como system prompt de verdade; o filtro de conteúdo do upstream permanece). Mitigação: o gate US4 decide go/no-go; se reprovar, registrar o que falta em vez de declarar pronto.
- O port é TS → Go: a lógica é portada, o código não é copiado. Mitigação: os frames e payloads estão mapeados acima; testes com mock WS cobrem o fluxo.

## Complexity Tracking

| Item | Por que | Alternativa mais simples rejeitada |
|---|---|---|
| Ensure por conta (não global) | O agente é por tenant; a rotação usa 8 contas | Um ID global só funcionaria se o agente existisse em todas as contas, o que não é garantido |
| Nova tabela `account_agents` | O vínculo é por conta e precisa sobreviver a restart | Guardar só em memória perderia o bind a cada restart e recriaria agentes |
