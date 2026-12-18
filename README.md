# FAQ Bot

FAQ Bot помогает компаниям отвечать на вопросы клиентов по их материалам. В веб-кабинете сотрудники создают агентов, проверяют диалоги и управляют балансом обращений.

| Компонент | Назначение |
| --- | --- |
| [Go API](backend/) | Кабинет, бизнес-правила, PostgreSQL и миграции |
| [AI-сервисы](ai/) | Воркер индексации из RabbitMQ и gRPC-сервис ответов по базе знаний через Ollama |
| [Контракты](contracts/) | OpenAPI, protobuf и сообщения AMQP |
| [Frontend](https://github.com/GlebDesign/faq-bot-frontend) | Веб-кабинет на React |

## Запуск Go API и PostgreSQL

Все команды Docker выполняются из корня backend-репозитория. Нужен Docker с Compose v2.

```sh
docker compose up -d --build
docker compose ps -a
curl -fsS http://127.0.0.1:8080/health/ready
```

Compose запускает PostgreSQL, применяет миграции сервисом `migrate` и затем поднимает Go API. Успешный `migrate` завершается с кодом 0. API доступен на `127.0.0.1:8080`, PostgreSQL с хоста — на `127.0.0.1:5433`. Для этого режима достаточно корневого [compose.yaml](compose.yaml).

Для входа в кабинет создайте локальный `backend/.env.compose` с параметрами тестового Supabase. `AUTH_ORIGIN` должен совпадать с адресом фронтенда в браузере. [Остальные настройки Go](docs/BACKEND.md#переменные-окружения)

```dotenv
SUPABASE_URL=https://YOUR_PROJECT.supabase.co
SUPABASE_KEY=YOUR_PUBLIC_KEY
AUTH_ORIGIN=http://127.0.0.1:5173
AUTH_ALLOW_INSECURE_HTTP=true
AGENT_CURSOR_KEY=REPLACE_WITH_RANDOM_KEY_AT_LEAST_32_BYTES
```

После изменения env-файла выполните `docker compose up -d api`.

## Запуск с RabbitMQ и Ollama

Рабочий [AI Compose](ai/compose.runtime.yaml) поднимает `ai-worker` и `ai-rag` из одного образа. Корневой профиль `ai` запускает gRPC probe для проверки транспорта.

### 1. Добавьте локальные сервисы и TLS-монты

Пример для локального стенда. Создайте `ai/.runtime/compose.local.yaml`. Пути монтирования в нём относятся к каталогу корневого `compose.yaml`. Храните локальные конфиги и ключи в игнорируемых Git каталогах. [Порядок путей в Docker Compose](https://docs.docker.com/compose/how-tos/multiple-compose-files/merge/)

```yaml
services:
  rabbitmq:
    image: rabbitmq:4.1-management-alpine
    hostname: rabbitmq
    environment:
      RABBITMQ_DEFAULT_USER: faq
      RABBITMQ_DEFAULT_PASS: local-rabbit-only
      RABBITMQ_SERVER_ADDITIONAL_ERL_ARGS: "-setcookie faq-local-cookie"
      RABBITMQ_CTL_ERL_ARGS: "-setcookie faq-local-cookie"
    volumes:
      - rabbitmq-data:/var/lib/rabbitmq

  ollama:
    image: ollama/ollama
    volumes:
      - ollama-models:/root/.ollama

  api:
    volumes:
      - ./ai/.runtime/tls/go-rag/client.crt:/run/faq/rag-client/client.crt:ro
      - ./ai/.runtime/tls/go-rag/client.key:/run/faq/rag-client/client.key:ro
      - ./ai/.runtime/tls/go-rag/server-ca.crt:/run/faq/rag-client/server-ca.crt:ro
      - ./ai/.runtime/tls/worker-api/server.crt:/run/faq/worker-server/server.crt:ro
      - ./ai/.runtime/tls/worker-api/server.key:/run/faq/worker-server/server.key:ro
      - ./ai/.runtime/tls/worker-api/client-ca.crt:/run/faq/worker-server/client-ca.crt:ro

volumes:
  rabbitmq-data:
  ollama-models:
```

Подготовьте два комплекта mTLS. Для Go → RAG ожидаются DNS SAN клиента `faq-backend.internal` и сервера `faq-ai`. Для воркер → Go ожидаются DNS SAN клиента `faq-index-worker.internal` и сервера `api`. Сертификаты сервера и клиента должны быть подписаны CA, которым доверяет соответствующая сторона. [Контракт и настройка TLS](backend/docs/AI_INTEGRATION.md)

Для локальной проверки можно создать оба комплекта скриптом проекта. Выполните в Python-окружении AI с установленными зависимостями из [requirements.lock.txt](ai/requirements.lock.txt), например с `ai/.venv/Scripts/python.exe` на Windows.

```sh
python -c "import sys; sys.path[:0] = ['ai/scripts', 'ai/src']; from verify_grpc import make_test_certs; make_test_certs('ai/.runtime/tls/go-rag'); make_test_certs('ai/.runtime/tls/worker-api', client_identity='faq-index-worker.internal', server_identity='api')"
```

Тестовые сертификаты действуют сутки. На Linux предоставьте UID 65532 чтение четырёх приватных ключей через узкий ACL или владение файлами.

```sh
setfacl --set u::rw-,u:65532:r--,g::---,m::r--,o::--- \
  ai/.runtime/tls/go-rag/client.key ai/.runtime/tls/go-rag/server.key \
  ai/.runtime/tls/worker-api/client.key ai/.runtime/tls/worker-api/server.key
```

### 2. Запустите зависимости и загрузите модели

```sh
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml up -d db rabbitmq ollama
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml run --rm --build migrate
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml exec rabbitmq rabbitmq-diagnostics -q ping
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml exec ollama ollama pull qwen3:1.7b
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml exec ollama ollama pull qwen3-embedding:0.6b
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml exec ollama ollama list
```

RabbitMQ принимает задания на индексацию и результаты обработки. Локальный Erlang cookie в примере одинаков у узла и его CLI, поэтому `rabbitmq-diagnostics` работает с тем же узлом. Ollama использует `qwen3:1.7b` для ответа и `qwen3-embedding:0.6b` для векторного поиска. Данные брокера и модели лежат в отдельных томах. [Образ RabbitMQ](https://hub.docker.com/_/rabbitmq) · [Ollama в Docker](https://docs.ollama.com/docker)

Если Ollama уже работает на хосте Docker Desktop, можно пропустить запуск контейнера Ollama, загрузить обе модели командой `ollama pull` на хосте и задать `OLLAMA_BASE_URL=http://host.docker.internal:11434` в AI-конфигурации ниже.

### 3. Настройте доступ AI и запустите API

В локальной БД один раз создайте роль для чтения снимка знаний. Откройте psql командой `docker compose exec db psql -U faq -d faqbot` и выполните SQL ниже.

```sql
CREATE ROLE faq_snapshot LOGIN PASSWORD 'local-snapshot-only';
ALTER ROLE faq_snapshot SET default_transaction_read_only = on;
GRANT SELECT (account_id, id, active_knowledge_revision, status, deleted_at) ON agents TO faq_snapshot;
GRANT SELECT (id, name, account_id, agent_id, current_version, tombstoned_at) ON documents TO faq_snapshot;
GRANT SELECT (account_id, agent_id, document_id, version, current_job_id, status, knowledge_revision) ON document_versions TO faq_snapshot;
GRANT SELECT (id, account_id, agent_id, document_id, document_version, knowledge_revision, status, event_type, attempt) ON jobs TO faq_snapshot;
GRANT SELECT (job_id, chunks) ON document_index_chunks TO faq_snapshot;
```

Допишите в `backend/.env.compose` параметры очереди, хранилища и двух TLS-подключений. Пароли в примерах подходят только для локального стенда.

```dotenv
AMQP_URL=amqp://faq:local-rabbit-only@rabbitmq:5672/%2F
AMQP_DOCUMENT_JOBS_DLQ=faq.ai-document-jobs.dlq
DOCUMENT_STORAGE=postgres
AI_ADDRESS=ai-rag:50051
AI_SERVER_NAME=faq-ai
AI_TLS_DIR=/run/faq/rag-client
AI_TIMEOUT=20s
AI_WORKER_LISTEN_ADDR=0.0.0.0:8443
AI_WORKER_TLS_DIR=/run/faq/worker-server
AI_WORKER_DNS_NAME=faq-index-worker.internal
```

Создайте `ai/.runtime/runtime.env`. Пути к TLS в этом файле отсчитываются от каталога `ai/`.

```dotenv
FAQ_AI_NETWORK=faq-bot-backend_default
OLLAMA_BASE_URL=http://ollama:11434
AI_AMQP_URL=amqp://faq:local-rabbit-only@rabbitmq:5672/%2F
AMQP_DOCUMENT_JOBS_DLQ=faq.ai-document-jobs.dlq
AI_WORKER_API_URL=https://api:8443
AI_WORKER_CLIENT_TLS_DIR=.runtime/tls/worker-api
AI_RAG_SERVER_TLS_DIR=.runtime/tls/go-rag
AI_SNAPSHOT_DATABASE_URL=postgresql://faq_snapshot:local-snapshot-only@db:5432/faqbot?sslmode=disable
```

```sh
docker compose --env-file ai/.runtime/runtime.env -f ai/compose.runtime.yaml up -d --build
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml up -d --build api
docker compose -f compose.yaml -f ai/.runtime/compose.local.yaml logs --tail=50 api
docker compose --env-file ai/.runtime/runtime.env -f ai/compose.runtime.yaml logs --tail=50 ai-worker ai-rag
curl -fsS http://127.0.0.1:8080/health/ready
```

Воркер объявляет очередь `faq.ai-document-jobs` и привязывает к ней `document.index` и `document.reindex`. Go читает отклонённые задания из DLQ, заданной одинаковым `AMQP_DOCUMENT_JOBS_DLQ` у обоих сервисов. Индекс и квитанции AI хранятся на общем постоянном томе `ai-index`. Для остановки выполните `docker compose down` с теми же файлами для каждого проекта. Том сохраняется при остановке. [Жизненный цикл заданий](backend/docs/DOCUMENT_JOBS.md)

## Веб-кабинет и проверка

Для кабинета нужен Node.js 22 или новее. Установите зависимости в отдельном терминале из [репозитория фронтенда](https://github.com/GlebDesign/faq-bot-frontend) и запустите режим `dev:api`.

```sh
npm ci
API_PROXY_TARGET=http://127.0.0.1:8080 npm run dev:api
```

Для PowerShell используйте:

```powershell
npm ci
$env:API_PROXY_TARGET = 'http://127.0.0.1:8080'
npm run dev:api
```

Откройте <http://127.0.0.1:5173>. Vite направляет `/api` в Go на `http://127.0.0.1:8080`. Для проверки RAG загрузите TXT через экран материалов или [API документов](backend/docs/DOCUMENT_API.md), дождитесь `ready` и задайте вопрос по файлу в тестовом чате уже опубликованного агента. Ответ должен содержать проверенную цитату. На новой БД для проверки заявок нужен тестовый пакет и [полномочие оператора](docs/MIGRATIONS.md#выдача-и-отзыв-полномочия-платформы).

## Дополнительная документация

- [Архитектура](docs/ARCHITECTURE.md)
- [Настройки Go API](docs/BACKEND.md)
- [HTTP API](docs/HTTP.md)
- [Миграции и права PostgreSQL](docs/MIGRATIONS.md)
- [Интеграция Go и AI](backend/docs/AI_INTEGRATION.md)
- [Настройка RabbitMQ](backend/docs/OUTBOX_RELAY.md)
- [Правила учёта обращений](docs/QUOTA.md)
- [Инструкция для релиза 0.0.4](docs/upgrade_cluster/release_0.0.4.md)
