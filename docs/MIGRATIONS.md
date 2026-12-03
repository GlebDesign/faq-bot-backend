# Накат миграций

API не создаёт таблицы при старте. Изменения схемы применяет отдельная программа
`cmd/migrate` на golang-migrate v4. В [каталоге SQL](../backend/migrations)
находятся пары `000001_identity`, `000002_audit`, `000003_agents`,
`000004_conversations`, `000005_agent_operations`, `000006_trial_bootstrap`,
`000007_chat_conversation_keys`, `000008_quota_foundation`,
`000009_package_requests`, `000010_package_decisions`,
`000011_widget_config_revisions`, `000012_support_tickets` и
`000013_visitor_contact_requests` и `000014_widget_sessions`
(`up.sql`/`down.sql`). Нужен PostgreSQL 15+ для `UNIQUE NULLS NOT DISTINCT`
в миграции 4; локальные проверки выполняются на 18.3.
Миграция 1 создаёт users/accounts/account_members/sessions, 2 — audit_events,
3–5 — агентов, диалоги, replay и cleanup requests, 6 — trial_bootstrap_intents,
7 — ключи повторного создания кабинетного диалога, 8 — пакеты, начисления, резервы
и расход обращений, 9 — заявки компаний и срок доступности пакетов,
10 — ручные решения и полномочие платформы, 11 — версии настроек виджета,
12 — обращения и полномочие оператора поддержки, 13 — контактные заявки
посетителей. Миграция 14 добавляет сессии виджетов и разрешённые источники. Текущая версия схемы — 14.
Runner не применяет файлы с номером ниже уже установленной версии. Если версия 6
ранее накатывалась из отдельной ветки без версий 3–5, остановить установку и
сверить фактическую схему с историей. Обычный повтор runner не добавит пропущенные
таблицы. Не сбрасывать version/dirty и не накатывать исторические SQL вручную
без отдельного согласованного плана восстановления.
Подготовка БД — в [DATABASE.md](DATABASE.md), обновление —
в [карточке 0.0.2](upgrade_cluster/release_0.0.2.md) только для исходного снимка
этого выпуска. Подготовка trial — существующая зависимость
[релиза 0.0.3](upgrade_cluster/release_0.0.3.md); наличие полного каталога
не подтверждает установку или приёмку на стенде.

## Окружение и подключение

Нужны доступная PostgreSQL и `DATABASE_URL` роли migrator. `MIGRATIONS_PATH`
необязателен: по умолчанию `./migrations` относительно рабочего каталога,
в Docker-образе `/migrations`. `.env` автоматически не загружается.
Все настройки и способы передачи — в [BACKEND.md](BACKEND.md#переменные-окружения).

Мигратор читает общий `config.Load`: неверные HTTP-параметры и частичный Auth
останавливают его запуск. В staging/production migrator не требует Supabase,
если все четыре Auth-переменные отсутствуют. Даже отдельная
`AUTH_ALLOW_INSECURE_HTTP=false` включает проверку полного Auth-набора.
Для подключения нужен endpoint, сохраняющий сессию: runner использует отдельное
соединение и advisory lock. Transaction/statement pooling отдельно не проверялся.

Администратор создаёт БД и роли штатным способом. Пароли в SQL не помещаются.
Примеры ниже рассчитаны на выделенную БД приложения и схему `public`.
Не использовать служебную схему `auth` Supabase. API и migrator должны видеть
одни таблицы через одинаковый `search_path`. При существующей схеме сначала
проверить историю и владельцев; не накатывать версию 1 поверх более новой версии.

## Роли и права

Обе роли имеют `LOGIN`, сетевой доступ и `CONNECT` к БД. Migrator нужны
`USAGE, CREATE` схемы и владение созданными таблицами, включая `schema_migrations`.
Суперпользователь, создание других ролей и БД приложению не требуются.

В `psql`, подключённом администратором к целевой БД, выполнить следующий SQL.
Заменить имена существующих ролей в `\set`; `DBNAME` — переменная самого psql:

```sql
\set ON_ERROR_STOP on
\set migrator_role REPLACE_MIGRATOR_ROLE
\set api_role REPLACE_API_ROLE
GRANT CONNECT ON DATABASE :"DBNAME" TO :"migrator_role", :"api_role";
GRANT USAGE, CREATE ON SCHEMA public TO :"migrator_role";
GRANT USAGE ON SCHEMA public TO :"api_role";
ALTER ROLE :"migrator_role" IN DATABASE :"DBNAME" SET search_path = public;
ALTER ROLE :"api_role" IN DATABASE :"DBNAME" SET search_path = public;
```

Проверить, что API не получает `CREATE` через PUBLIC или членство в других ролях.
Узкие GRANT не отменяют уже существующие привилегии. Если таблицы созданы раньше
другим владельцем, права и владение согласовать до миграции.

## Проверка перед накатом

Подключиться к целевой БД как migrator из любого каталога:

```sh
psql "$MIGRATOR_DATABASE_URL" -v ON_ERROR_STOP=1
```

В psql сначала выполнить:

```sql
SELECT to_regclass('public.schema_migrations') AS history;
SELECT tablename, tableowner FROM pg_tables
WHERE schemaname='public'
  AND tablename IN ('schema_migrations','users','accounts','account_members','sessions','audit_events','agents','conversations','messages','message_sources','ai_requests','agent_operations','agent_cleanup_requests','trial_bootstrap_intents','quota_packages','quota_allocations','quota_reservations','quota_usage_events','package_requests','platform_package_managers','package_request_decisions','widget_configs','support_tickets','support_ticket_history','platform_support_operators','visitor_contact_requests','visitor_contact_create_replays','visitor_contact_status_replays','widget_allowed_origins','widget_sessions')
ORDER BY tablename;
```

Если history равен NULL и таблиц приложения нет, это новая схема.
Если таблицы приложения уже есть без history, остановиться для сверки, не запускать
runner поверх них. Если history не NULL, отдельно выполнить:

```sql
SELECT version, dirty FROM public.schema_migrations;
```

Версии 1–13 с dirty=false допускают обновление до 14 после сверки фактической
схемы и исторических файлов. Чистая версия 14 допускает повтор того же каталога.
Dirty=true или версия выше 14 требуют остановки и проверки
по разделу ошибок. Пустая history допускается только при отсутствии таблиц
приложения. Существующую схему сверить с применёнными миграциями до продолжения.

## Резервная копия

Перед изменением существующей БД сохранить резервную копию вне Git. Версия
`pg_dump` должна быть не старше сервера; сверить `pg_dump --version` и
`SHOW server_version;`. У роли копирования должен быть доступ ко всем таблицам.
Пример из корня репозитория, с заранее экспортированным `MIGRATOR_DATABASE_URL`
или DSN отдельной backup-роли:

```sh
set -e
umask 077
backup_dir=$(mktemp -d ../faqbot-before-migration.XXXXXX)
pg_dump --format=custom --file="$backup_dir/database.dump" "$MIGRATOR_DATABASE_URL"
pg_restore --list "$backup_dir/database.dump" > "$backup_dir/contents.txt"
printf 'Резервная копия: %s\n' "$backup_dir/database.dump"
```

`pg_restore --list` проверяет читаемость архива, но не заменяет пробное
восстановление в отдельную БД. Для первой установки сохранить параметры БД,
ролей и исходный конфиг прокси. `MIGRATOR_DATABASE_URL` — имя переменной примера,
приложение его не читает: runner принимает только `DATABASE_URL`.

## Запуск runner

Прямой запуск из корня репозитория, с Go 1.24+ и заранее экспортированным
`MIGRATOR_DATABASE_URL`. Подстановка URL должна содержать роль migrator,
percent-encoded пароль и согласованные параметры TLS:

```sh
cd backend
env -u SUPABASE_URL -u SUPABASE_KEY -u AUTH_ORIGIN -u AUTH_ALLOW_INSECURE_HTTP -u AGENT_CURSOR_KEY \
  APP_ENV=production DATABASE_URL="$MIGRATOR_DATABASE_URL" \
  MIGRATIONS_PATH=./migrations go run ./cmd/migrate
```

Ожидаются exit code 0 и JSON-лог `migrations are up to date`.
Runner вызывает `Up()` и применяет все ожидающие миграции из указанного каталога.
На пустой БД это 000001–000014, на версии 2 — 000003–000014, на версии 13 —
000014. При чистой версии 14 повтор не меняет схему. Не подменять каталог неполным
набором SQL ради выбора одной миграции. Повторный запуск
той же команды допустим: уже применённая миграция повторно не выполняется.

Для уже собранного образа из любого каталога на Docker-хосте заранее задать
`IMAGE_ID` (ID выбранного образа) и `MIGRATOR_ENV_FILE` (абсолютный путь к
защищённому env-файлу мигратора):

```sh
docker run --rm --env-file "$MIGRATOR_ENV_FILE" \
  --entrypoint /migrate "$IMAGE_ID"
```

Образ должен быть собран заранее; опубликованный образ не предполагается.
Env-файл мигратора содержит
`APP_ENV=production`, `DATABASE_URL` роли migrator и `MIGRATIONS_PATH=/migrations`,
без Auth-переменных. Не запускать runner в каждой реплике API.
API разворачивается после успешной миграции и выдачи прав.

`127.0.0.1` внутри контейнера указывает на него самого. При отдельной Docker-сети
добавить `--network` с её именем. CA-файл можно подключить read-only аргументом
`--mount type=bind,src=/REPLACE_HOST_CA_FILE,dst=/run/db-ca.pem,readonly`
и добавить `sslrootcert=/run/db-ca.pem` в контейнерный DSN.
Файл должен быть читаем пользователем образа `65532:65532`, например иметь режим
644 для публичного CA без приватного ключа. Хостовые `psql`/`pg_dump` используют
доступные с хоста адрес и путь CA; контейнерный DSN может отличаться.

## Проверка результата

Из любого каталога с psql и `MIGRATOR_DATABASE_URL` той же БД:

```sh
psql "$MIGRATOR_DATABASE_URL" -v ON_ERROR_STOP=1
```

В открытом psql выполнить:

```sql
SELECT version, dirty FROM public.schema_migrations;
SELECT name, to_regclass('public.' || name) AS actual_table
FROM (VALUES ('users'), ('accounts'), ('account_members'), ('sessions'), ('audit_events'), ('agents'), ('conversations'), ('messages'), ('message_sources'), ('ai_requests'), ('agent_operations'), ('agent_cleanup_requests'), ('trial_bootstrap_intents'), ('quota_packages'), ('quota_allocations'), ('quota_reservations'), ('quota_usage_events'), ('package_requests'), ('platform_package_managers'), ('package_request_decisions'), ('widget_configs'), ('support_tickets'), ('support_ticket_history'), ('platform_support_operators'), ('visitor_contact_requests'), ('visitor_contact_create_replays'), ('visitor_contact_status_replays'), ('widget_allowed_origins'), ('widget_sessions')) AS t(name);
SELECT to_regclass('public.sessions_expiry_idx') AS expiry_index,
       to_regclass('public.conversations_member_create_key_idx') AS conversation_key_index;
SELECT indexname, indexdef FROM pg_indexes
WHERE schemaname='public' AND tablename='audit_events' ORDER BY indexname;
SELECT conname, contype, convalidated, pg_get_constraintdef(oid)
FROM pg_constraint WHERE conrelid='public.audit_events'::regclass
ORDER BY conname;
SELECT tablename, tableowner FROM pg_tables
WHERE schemaname='public'
  AND tablename IN ('schema_migrations','users','accounts','account_members','sessions','audit_events','agents','conversations','messages','message_sources','ai_requests','agent_operations','agent_cleanup_requests','trial_bootstrap_intents','quota_packages','quota_allocations','quota_reservations','quota_usage_events','package_requests','platform_package_managers','package_request_decisions','widget_configs','support_tickets','support_ticket_history','platform_support_operators','visitor_contact_requests','visitor_contact_create_replays','visitor_contact_status_replays','widget_allowed_origins','widget_sessions')
ORDER BY tablename;
```

Ожидаются одна строка `version=14, dirty=false`, двадцать девять ненулевых `actual_table`,
индекс сессий, индекс ключей диалогов, шесть индексов аудита (PK, unique ключ и четыре поисковых)
и владелец-migrator. Все ограничения должны быть валидны и соответствовать
[000002 up](../backend/migrations/000002_audit.up.sql): PK/unique, FK компании,
CHECK scope/account/actor/entity/outcome, корреляционных полей, source и JSONB.
SQL проверяет форму action/entity, но не весь прикладной каталог и whitelist
metadata из [AUDIT.md](AUDIT.md). На новой БД таблицы данных
пусты. После повторного runner версия и `dirty` остаются такими же.
Ограничения новых таблиц сверяются с [000003 up](../backend/migrations/000003_agents.up.sql)
[000004 up](../backend/migrations/000004_conversations.up.sql) и
[000005 up](../backend/migrations/000005_agent_operations.up.sql): account/agent и
conversation/message composite FK, XOR visitor/member, unique public_id,
NULLS NOT DISTINCT scope key, state/result checks. Подробности и ограничения
источников — в [DATABASE.md](DATABASE.md#агенты-и-диалоги).
Наличие таблиц само по себе не подтверждает историю и права API.
Для `trial_bootstrap_intents` сверить PK по account_id, FK на accounts,
NOT NULL для всех полей и CHECK единственного состояния pending с
[000006 up](../backend/migrations/000006_trial_bootstrap.up.sql).
Миграция 8 сохраняет намерения и данные версии 7. Начисление появится при
следующем bootstrap для компании с намерением. Проверить уникальность trial
по намерению, составные FK компании и уникальные ключи расхода по
[000008 up](../backend/migrations/000008_quota_foundation.up.sql).
[Миграция 9](../backend/migrations/000009_package_requests.up.sql) сохраняет
существующие пакеты без срока доступности. Новая таблица заявок пуста. Для неё
проверить уникальный ключ по компании, инициатору и хешу ключа POST, связи с
компанией, пользователем и пакетом, а также права на функции блокировки
членства и отмены. Индекс `quota_usage_events_account_idx` строится обычным
`CREATE INDEX` в транзакции и блокирует запись расхода до её завершения.
Обновление БД с рабочим журналом расхода проводить в окно обслуживания.

[Миграция 10](../backend/migrations/000010_package_decisions.up.sql)
сохраняет открытые и закрытые заявки версии 9, каталог и начисления. Таблицы
решений и полномочий после наката пустые. Сверить уникальность решения по ID
заявки, хеша ключа по инициатору, связи начисления со снимком заявки и
исполнение функции решения только ролью API. Перед запуском PATCH выдать
права API и проверить полномочие назначенного оператора.

[Миграция 13](../backend/migrations/000013_visitor_contact_requests.up.sql)
создаёт таблицы контактных заявок и ключей идемпотентности. При откате
миграция отказывается удалять таблицы с существующими заявками. После
восстановления резервной копии выполните
`SELECT public.purge_expired_visitor_contacts();` до открытия доступа к API.

## Права API после миграции

В psql, подключённом владельцем таблиц или администратором к той же БД:

```sql
\set ON_ERROR_STOP on
\set api_role REPLACE_API_ROLE
BEGIN;
GRANT SELECT, INSERT ON public.users, public.accounts, public.account_members TO :"api_role";
GRANT SELECT, INSERT, UPDATE, DELETE ON public.sessions TO :"api_role";
REVOKE UPDATE, DELETE, TRUNCATE ON public.audit_events FROM :"api_role";
GRANT SELECT, INSERT ON public.audit_events TO :"api_role";
REVOKE UPDATE, DELETE, TRUNCATE ON public.trial_bootstrap_intents FROM :"api_role";
GRANT INSERT ON public.trial_bootstrap_intents TO :"api_role";
GRANT EXECUTE ON FUNCTION public.grant_trial_quota(uuid,uuid,integer,integer) TO :"api_role";
GRANT SELECT ON public.quota_packages, public.quota_allocations, public.quota_reservations, public.quota_usage_events TO :"api_role";
GRANT SELECT ON public.package_requests TO :"api_role";
GRANT INSERT (id, account_id, requested_by, package_id, request_count, key_hash)
  ON public.package_requests TO :"api_role";
GRANT EXECUTE ON FUNCTION public.lock_package_request_member(uuid,uuid),
  public.cancel_package_request(uuid,uuid) TO :"api_role";
GRANT EXECUTE ON FUNCTION public.decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid)
  TO :"api_role";
GRANT SELECT ON public.support_tickets TO :"api_role";
GRANT SELECT (ticket_id, position, status, changed_at) ON public.support_ticket_history TO :"api_role";
GRANT EXECUTE ON FUNCTION public.create_support_ticket(uuid,uuid,bytea,uuid,uuid,text,text,text),
  public.change_support_ticket_status(uuid,uuid,bytea,uuid,uuid,text) TO :"api_role";
GRANT SELECT, INSERT, UPDATE ON public.agents, public.agent_operations TO :"api_role";
GRANT SELECT (account_id, agent_id, draft), UPDATE (draft) ON public.widget_configs TO :"api_role";
GRANT INSERT ON public.agent_cleanup_requests TO :"api_role";
GRANT SELECT, INSERT ON public.conversations, public.messages, public.ai_requests TO :"api_role";
GRANT EXECUTE ON FUNCTION public.lock_chat_write(uuid,uuid,uuid,uuid) TO :"api_role";
GRANT INSERT ON public.quota_reservations, public.quota_usage_events TO :"api_role";
GRANT UPDATE (state, finalized_at) ON public.quota_reservations TO :"api_role";
GRANT UPDATE (state, result) ON public.ai_requests TO :"api_role";
GRANT UPDATE (status, answer) ON public.messages TO :"api_role";
GRANT SELECT ON public.visitor_contact_requests,
  public.visitor_contact_create_replays, public.visitor_contact_status_replays TO :"api_role";
GRANT INSERT (id, account_id, agent_id, visitor_id, conversation_id, message_id,
  contact, consent_version, created_at, contact_expires_at)
  ON public.visitor_contact_requests TO :"api_role";
GRANT INSERT ON public.visitor_contact_create_replays, public.visitor_contact_status_replays TO :"api_role";
GRANT UPDATE (status) ON public.visitor_contact_requests TO :"api_role";
GRANT EXECUTE ON FUNCTION public.purge_expired_visitor_contacts() TO :"api_role";
GRANT SELECT ON public.widget_allowed_origins TO :"api_role";
GRANT SELECT, INSERT ON public.widget_sessions TO :"api_role";
GRANT SELECT (company_name) ON public.accounts TO :"api_role";
GRANT SELECT (published) ON public.widget_configs TO :"api_role";
GRANT EXECUTE ON FUNCTION public.lock_active_widget_session(bytea,uuid),
  public.purge_expired_widget_sessions() TO :"api_role";
COMMIT;
```

Эти права покрывают Auth, выдачу trial, чтение остатка, аудит, CRUD агентов,
черновики виджетов, кабинетный чат, заявки на пакеты и обращения в поддержку. `grant_trial_quota` читает намерение и записывает начисление
от имени migrator. PUBLIC не имеет EXECUTE. API версии 7 продолжает записывать
намерения с прежними правами. Прямой INSERT в начисления роли API не требуется. UPDATE agent_operations нужен
для SELECT FOR UPDATE и сохранения результата; INSERT cleanup — для pending
заявки в общей tx. API не получает DELETE/TRUNCATE этих таблиц. Для завершения
запроса и восстановления резерва выдаётся UPDATE только на столбцы состояния
и результата, перечисленные выше. Право UPDATE на agents используется также для
блокировки FOR SHARE на агенте. Функция `lock_chat_write` от имени migrator
блокирует строку членства и, при приёме сообщения, строку диалога. Прямое право
UPDATE на `account_members` и `conversations` роли API не требуется.
Для новой заявки разрешён INSERT только в перечисленные столбцы, поэтому она
создаётся со статусом `pending`. `cancel_package_request` выполняется от имени
migrator и переводит в `cancelled` только pending-заявку указанной компании.
`lock_package_request_member` выполняется от имени migrator и берёт FOR SHARE
на актуальное членство owner/admin. Транзакция сначала ждёт advisory-блокировку
ключа POST или идентификатора отмены, затем блокирует членство. Порядок между
отзывом прав и мутацией определяется тем, кто первым блокирует строку членства.
Роли API достаточно EXECUTE на обе функции. У PUBLIC нет EXECUTE. Роли API
не выдаются UPDATE, DELETE или TRUNCATE для заявок и права записи в каталог.
`decide_package_request` от имени migrator проверяет платформенное полномочие
и записывает решение и начисление. Функцию вызывает только Go API внутри
транзакции, в которой `AuditService.WriteInTx` записывает аудит решения.
Операторы принимают решения через PATCH. Для этой функции API получает только
EXECUTE, PUBLIC не получает EXECUTE. Роль API не получает права на таблицы
`platform_package_managers` и `package_request_decisions` и прямые права записи
в `quota_allocations`.
API не нужны DDL-права, доступ к `schema_migrations` и sequences; UUID создаёт Go.
SELECT для `accounts` можно не выдавать при строго минимальной политике:
текущий код только вставляет в неё строки. После миграции другой ролью API
не получает табличные права автоматически. SELECT на audit_events нужен для
сравнения повторов. Изменение журнала ограничено INSERT; это не запрещает
доверенной серверной роли чтение таблицы. HTTP API чтения и tenant RBAC журнала
пока отсутствуют. Проверить, что UPDATE/DELETE/TRUNCATE не унаследованы от других
ролей или PUBLIC; точечный REVOKE не отменяет унаследованные права.

Подключиться как API из любого каталога с `API_DATABASE_URL`:

```sh
psql "$API_DATABASE_URL" -v ON_ERROR_STOP=1
```

В psql проверить:

```sql
SELECT current_user, current_database(), current_schema();
SELECT
  has_schema_privilege(current_user,'public','USAGE') AS schema_usage,
  (has_table_privilege(current_user,'public.users','SELECT')
   AND has_table_privilege(current_user,'public.users','INSERT')) AS users_access,
  has_table_privilege(current_user,'public.accounts','INSERT') AS accounts_access,
  (has_table_privilege(current_user,'public.account_members','SELECT')
   AND has_table_privilege(current_user,'public.account_members','INSERT')) AS members_access,
  (has_table_privilege(current_user,'public.sessions','SELECT')
   AND has_table_privilege(current_user,'public.sessions','INSERT')
   AND has_table_privilege(current_user,'public.sessions','UPDATE')
   AND has_table_privilege(current_user,'public.sessions','DELETE')) AS sessions_access,
  (has_table_privilege(current_user,'public.audit_events','SELECT')
   AND has_table_privilege(current_user,'public.audit_events','INSERT')) AS audit_access,
  has_table_privilege(current_user,'public.trial_bootstrap_intents','INSERT') AS trial_insert,
  has_table_privilege(current_user,'public.audit_events','UPDATE') AS audit_update,
  has_table_privilege(current_user,'public.audit_events','DELETE') AS audit_delete,
  has_table_privilege(current_user,'public.audit_events','TRUNCATE') AS audit_truncate,
  has_table_privilege(current_user,'public.trial_bootstrap_intents','UPDATE') AS trial_update,
  has_table_privilege(current_user,'public.trial_bootstrap_intents','DELETE') AS trial_delete,
  has_table_privilege(current_user,'public.trial_bootstrap_intents','TRUNCATE') AS trial_truncate;
SELECT
  (has_table_privilege(current_user,'public.agents','SELECT')
   AND has_table_privilege(current_user,'public.agents','INSERT')
   AND has_table_privilege(current_user,'public.agents','UPDATE')) AS agents_access,
  (has_table_privilege(current_user,'public.agent_operations','SELECT')
   AND has_table_privilege(current_user,'public.agent_operations','INSERT')
   AND has_table_privilege(current_user,'public.agent_operations','UPDATE')) AS agent_operations_access,
  has_table_privilege(current_user,'public.agent_cleanup_requests','INSERT') AS cleanup_insert;
SELECT
  (has_column_privilege(current_user,'public.widget_configs','account_id','SELECT')
   AND has_column_privilege(current_user,'public.widget_configs','agent_id','SELECT')
   AND has_column_privilege(current_user,'public.widget_configs','draft','SELECT')
   AND has_column_privilege(current_user,'public.widget_configs','draft','UPDATE')) AS widget_draft_access,
  has_column_privilege(current_user,'public.widget_configs','published','SELECT')
   OR has_column_privilege(current_user,'public.widget_configs','published','UPDATE') AS widget_published_access,
  has_any_column_privilege(current_user,'public.widget_configs','INSERT')
   OR has_table_privilege(current_user,'public.widget_configs','DELETE,TRUNCATE') AS widget_row_write;
SELECT name,
       has_table_privilege(current_user,'public.' || name,'SELECT')
       AND has_table_privilege(current_user,'public.' || name,'INSERT') AS chat_access
FROM (VALUES ('conversations'), ('messages'), ('ai_requests')) AS t(name);
SELECT has_function_privilege(current_user,'public.lock_chat_write(uuid,uuid,uuid,uuid)','EXECUTE') AS chat_write_access;
SELECT has_function_privilege(current_user,'public.grant_trial_quota(uuid,uuid,integer,integer)','EXECUTE') AS trial_grant,
       has_table_privilege(current_user,'public.quota_allocations','SELECT')
       AND has_table_privilege(current_user,'public.quota_reservations','SELECT') AS quota_read,
       has_table_privilege(current_user,'public.quota_allocations','INSERT') AS quota_direct_insert;
SELECT has_table_privilege(current_user,'public.quota_packages','SELECT')
       AND has_table_privilege(current_user,'public.quota_usage_events','SELECT') AS package_balance_read,
       has_table_privilege(current_user,'public.package_requests','SELECT') AS package_requests_read,
       has_any_column_privilege(current_user,'public.package_requests','UPDATE') AS package_request_update,
       has_table_privilege(current_user,'public.package_requests','DELETE') AS package_request_delete,
       has_table_privilege(current_user,'public.package_requests','TRUNCATE') AS package_request_truncate,
       has_any_column_privilege(current_user,'public.account_members','UPDATE') AS membership_update,
       has_table_privilege(current_user,'public.account_members','DELETE') AS membership_delete,
       has_function_privilege(current_user,'public.lock_package_request_member(uuid,uuid)','EXECUTE') AS package_request_member_lock,
       has_function_privilege(current_user,'public.cancel_package_request(uuid,uuid)','EXECUTE') AS package_request_cancel;
SELECT column_name,
       has_column_privilege(current_user,'public.package_requests',column_name,'INSERT') AS actual_insert,
       column_name IN ('id','account_id','requested_by','package_id','request_count','key_hash') AS expected_insert
FROM information_schema.columns
WHERE table_schema='public' AND table_name='package_requests'
ORDER BY ordinal_position;
SELECT has_function_privilege(current_user,'public.decide_package_request(uuid,uuid,uuid,bytea,text,text,text,text,text,uuid)','EXECUTE') AS package_decide,
       has_any_column_privilege(current_user,'public.platform_package_managers','SELECT,INSERT,UPDATE')
       OR has_table_privilege(current_user,'public.platform_package_managers','DELETE,TRUNCATE,TRIGGER') AS manager_table_access,
       has_any_column_privilege(current_user,'public.package_request_decisions','SELECT,INSERT,UPDATE')
       OR has_table_privilege(current_user,'public.package_request_decisions','DELETE,TRUNCATE,TRIGGER') AS decision_table_access,
       has_any_column_privilege(current_user,'public.quota_allocations','INSERT,UPDATE')
       OR has_table_privilege(current_user,'public.quota_allocations','DELETE,TRUNCATE,TRIGGER') AS allocation_write;
SELECT rolsuper, rolcreatedb, rolcreaterole, rolbypassrls
FROM pg_roles WHERE rolname=current_user;
SELECT has_schema_privilege(current_user,'public','CREATE') AS schema_create;
SELECT tablename FROM pg_tables
WHERE schemaname='public' AND tableowner=current_user;
```

Ожидаются роль API, целевая БД, схема `public`, положительные проверки
Auth/CRUD, трёх таблиц чата и исполнения `lock_chat_write`, audit_update/audit_delete/audit_truncate=false и
trial_update/trial_delete/trial_truncate=false. Ожидаются trial_grant=true,
quota_read=true, quota_direct_insert=false, четыре административных флага
`false`, `schema_create=false` и отсутствие таблиц
во владении API. Для пакетов ожидаются положительные проверки чтения, блокировки членства и отмены через функцию. Для каждого столбца заявки
`actual_insert` должен совпасть с `expected_insert`. Проверки
`package_request_update`, `package_request_delete`, `package_request_truncate`,
`membership_update` и `membership_delete` должны быть false. При другом результате администратор проверяет унаследованные
привилегии и роли. Эти запросы не меняют grants и не заменяют пробный вход:
RLS и дополнительные ограничения существующей БД могут влиять на запросы.

Для решения ожидаются `package_decide=true`, `manager_table_access=false`,
`decision_table_access=false` и `allocation_write=false`.
Для виджета ожидаются `widget_draft_access=true`, `widget_published_access=false`
и `widget_row_write=false`. Начальные строки создаёт триггер миграции 11.

Seed-данные не требуются, в том числе для `audit_events`. Не вставлять
фиктивные события в рабочий журнал для проверки установки. При первом успешном входе/регистрации приложение
создаёт пользователя, компанию, членство `owner` с `audit_read=false` и одно
намерение и начисление trial в одной транзакции. Сессии создаёт backend; пароли и пользователей Supabase вручную
в SQL не вставлять. Повторный вход того же subject сохраняет компанию.

## Выдача и отзыв полномочия платформы

Сергей или назначенный ответственный берёт проверенный внутренний `user_id` из
идентичности пользователя после входа и сверяет его с `public.users.id` в
целевой БД. Членство owner/admin в компании не даёт права решать заявки.
Выдачу выполнить в psql от имени администратора БД с доступом к таблице
полномочий. Подставить проверенный UUID в `operator_id`.

```sql
\set ON_ERROR_STOP on
\set operator_id REPLACE_VERIFIED_INTERNAL_UUID
SELECT id FROM public.users WHERE id = :'operator_id'::uuid;
INSERT INTO public.platform_package_managers (user_id)
VALUES (:'operator_id'::uuid)
ON CONFLICT (user_id) DO NOTHING;
SELECT user_id, granted_at FROM public.platform_package_managers WHERE user_id = :'operator_id'::uuid;
```

При отзыве в той же БД выполнить следующие команды с нужным `operator_id`.

```sql
DELETE FROM public.platform_package_managers WHERE user_id = :'operator_id'::uuid;
SELECT NOT EXISTS (
  SELECT 1 FROM public.platform_package_managers WHERE user_id = :'operator_id'::uuid
) AS revoked;
```

При действующей транзакции решения DELETE ждёт её окончания. После
подтверждённого отзыва следующий PATCH, включая повтор сохранённого решения,
даёт 403. Для выдачи и отзыва используется SQL, HTTP-маршрута нет.

## Полномочие оператора поддержки

Роль API читает тикеты и поля истории `ticket_id`, `position`, `status` и
`changed_at`. Запись проходит через функции `create_support_ticket` и
`change_support_ticket_status` с `SECURITY DEFINER` и фиксированным
`search_path`. Исполнение для PUBLIC отозвано. Проверьте, что у роли API
нет прямых прав записи в тикеты и историю, чтения ключей повторов и доступа к
`platform_support_operators`. Также нужны обычные права SELECT и INSERT
для записи событий в `audit_events`.

Для выдачи под администратором БД сверьте UUID оператора с `public.users.id`
и подставьте его в переменную psql `operator_id`.

```sql
\set ON_ERROR_STOP on
\set operator_id REPLACE_VERIFIED_INTERNAL_UUID
SELECT id FROM public.users WHERE id = :'operator_id'::uuid;
INSERT INTO public.platform_support_operators (user_id)
VALUES (:'operator_id'::uuid)
ON CONFLICT (user_id) DO NOTHING;
SELECT user_id, granted_at FROM public.platform_support_operators WHERE user_id = :'operator_id'::uuid;
```

Выдача права на пакеты и роль владельца компании не дают полномочия поддержки.
Отзыв этого полномочия выполняется в той же БД.

```sql
DELETE FROM public.platform_support_operators WHERE user_id = :'operator_id'::uuid;
SELECT NOT EXISTS (
  SELECT 1 FROM public.platform_support_operators WHERE user_id = :'operator_id'::uuid
) AS revoked;
```

DELETE ждёт завершения операций, которые удерживают блокировку полномочия.
После фиксации отзыва запрос PATCH и повтор старой операции возвращают 403.
В той же транзакции PATCH проверяет и блокирует членство оператора в компании
его сессии. Если членство отозвано до этой проверки, операция и повтор дают 403.
Проверка с ограниченной ролью запускается с
[`TEST_SUPPORT_ROLE`](DATABASE.md#sql-тесты).

## Проверка основания и аудита решения

Оператор платформы открывает внешний заказ или согласованную внутреннюю
запись, сверяет компанию и позицию пакета с заявкой и проверяет, что позицию
ещё не начисляли. Если требуется сверка с БД, администратор с доступом на
чтение решений ищет предыдущие выдачи по виду и безопасному ID основания.
Один заказ может содержать несколько позиций. Совпадения проверяют по
внешнему заказу или внутренней записи.

```sql
\set basis_kind external_order
\set basis_reference ORD-12345
SELECT d.request_id, r.account_id, r.package_id, r.request_count, d.decided_at
FROM public.package_request_decisions d
JOIN public.package_requests r ON r.id = d.request_id
WHERE d.basis_kind = :'basis_kind' AND d.basis_reference = :'basis_reference'
  AND d.status = 'approved'
ORDER BY d.decided_at;
```

Чтобы найти аудит, подставить UUID заявки в `package_request_id`.

```sql
\set package_request_id REPLACE_PACKAGE_REQUEST_UUID
SELECT action, outcome, account_id, actor_type, actor_id, occurred_at, request_id, metadata
FROM public.audit_events
WHERE entity_type = 'package' AND entity_id = (:'package_request_id'::uuid)::text
ORDER BY occurred_at, id;
```

`request_id` в журнале создаёт Go API. Клиентский X-Request-ID используется
для HTTP-корреляции и не становится доверенным идентификатором аудита.

## Проверка данных авторизации

После входа нового тестового пользователя и logout из любого каталога подключиться
под migrator/диагностической ролью. UUID взять из identity ответа входа:

```sh
psql "$MIGRATOR_DATABASE_URL" -v ON_ERROR_STOP=1 \
  -v user_id=REPLACE_USER_UUID -v account_id=REPLACE_ACCOUNT_UUID
```

В psql выполнить:

```sql
SELECT u.id AS user_id, a.id AS account_id, m.role, m.audit_read
FROM public.users u
JOIN public.account_members m ON m.user_id=u.id
JOIN public.accounts a ON a.id=m.account_id
WHERE u.id=:'user_id'::uuid AND a.id=:'account_id'::uuid;
SELECT count(*) AS active_sessions
FROM public.sessions
WHERE user_id=:'user_id'::uuid AND account_id=:'account_id'::uuid
  AND revoked_at IS NULL AND expires_at>now() AND idle_expires_at>now();
```

Ожидается одна строка членства; для нового subject — owner и audit_read=false.
Сразу после logout в изолированном тесте без других входов active_sessions=0.
Отозванная строка может остаться до следующей выдачи сессии. Проверка HTTP 401
только после удаления cookie сама по себе не подтверждает отзыв серверной сессии.

## Если произошла ошибка

Ожидание блокировки ограничено 5s, выполнение SQL — 30s. SIGINT/SIGTERM
останавливает обработку перед следующим файлом; текущий SQL может выполняться
до таймаута. `dirty=true` означает незавершённое применение миграции.

Остановить дальнейшую установку, сохранить копию, проверить фактическую схему
и выяснить, какие команды успели выполниться. Не запускать up.sql напрямую
через psql, не менять версию наугад и не сбрасывать dirty автоматически.
После проверки можно убрать частичные изменения и повторить миграцию либо
завершить изменение вручную. Для исправления номера версии нужен внешний
CLI golang-migrate v4 с драйверами file/postgres: встроенный runner не имеет
команды `force`. Номер выбирается по реальной схеме, затем снова выполняются
runner и проверки версии/dirty.

На новой БД пустой каталог даёт пустую историю версий. На БД с применёнными
миграциями отсутствие исторических файлов считается ошибкой.

## Новые миграции и откат

Имя файла содержит номер, название и `.up.sql`/`.down.sql`. Следующая миграция
получает новый номер; уже применённые SQL-файлы не меняются. Во всех парах
используются явные `BEGIN`/`COMMIT`. Операции вне транзакций, например
`CREATE INDEX CONCURRENTLY`, требуют отдельного файла и плана восстановления.

Встроенный runner выполняет только `up`. Для отката API, использующего миграцию
13, сохраните таблицы заявок. Перед SQL-откатом проверьте, что заявок нет и запись
остановлена. При отказе SQL-отката сторонний runner может пометить версию как
`dirty` до выполнения SQL. В таком случае сверяйте фактическую схему перед
восстановлением истории миграций.

Down версии 12 проверяет, что нет
тикетов и действующих полномочий поддержки, затем удаляет таблицы и функции
этой версии. Для отката API сохраните схему и данные тикетов.

Down версии 11 удаляет настройки и триггер виджета, а также сохранённые повторы
операций с черновиком. Агенты и операции их CRUD сохраняются.

Down версии 10 удаляет таблицы
полномочий и решений, связи с начислениями и функцию PATCH, когда обе таблицы
пусты. При действующем полномочии или сохранённом решении down прерывается до
удаления данных.
Для отката API сохранить схему 10 и убрать маршрут с прокси.

Down версии 9 удаляет заявки,
функции блокировки членства и отмены, индекс чтения расхода по компании и настройки срока доступности
каталога. Пакеты, начисления и расход версии 8 сохраняются. Для обычного отката
приложения сохранить схему и заявки.

Down версии 8 удаляет пакеты, начисления,
резервы и журнал расхода. Версия 7 и её намерения сохраняются. Повторный up
создаёт пустые таблицы. Bootstrap снова сможет выдать trial по сохранённому
намерению, поэтому down/up может потерять историю расхода и изменить остаток.
При откате приложения до версии 7 сохранить схему 8.

Down версии 7 удаляет хеши ключей создания
кабинетных диалогов, индекс и функцию блокировки. Диалоги и сообщения сохраняются. После down/up
повтор старого ключа создания может открыть новый диалог.

Down версии 6 удаляет
`trial_bootstrap_intents` и теряет сохранённые намерения. Перед откатом остановить
новый API и сохранить копию. Обычный откат приложения сохраняет схему и намерения;
предыдущий API их не обрабатывает. На время отката отключить новые регистрации:
старый API создаёт компании без намерений, и последующее обновление не
добавит их для уже известных subject. Если такие регистрации всё же произошли,
нужна отдельная согласованная сверка eligibility и восстановление намерений;
автоматической процедуры восстановления сейчас нет. При повторном up потерянные намерения не
восстанавливаются: bootstrap не создаёт их для старого subject. Поэтому down/up
не является безопасным способом отката данных.
Down версии 5 удаляет cleanup requests
и replay агентов; их сохранённые ключи и результаты теряются. Down версии 4 удаляет ai_requests,
message_sources, messages и conversations; down версии 3 — agents.
Миграции откатываются в обратном порядке номеров. В новых down нет CASCADE и удаления
identity/audit; вместе с conversations удаляется SECURITY DEFINER
function check_conversation_member. Down версии 2 удаляет только
`audit_events` с журналом; down версии 1 — четыре таблицы авторизации.
Прямое исполнение down через psql не меняет `schema_migrations` и оставит
историю несогласованной. Откат приложения
обычно сохраняет БД; для первой установки можно остановить API и убрать его
маршрут из прокси, оставив данные. Разрушительный откат схемы требует отдельного
решения, остановки всех писателей, резервной копии и внешнего golang-migrate
для `down 1` либо восстановления копии. Восстановление теряет записи после
создания копии и не откатывает пользователей Supabase.

## Проверка версии 8

27.11.2026 на PostgreSQL 18.3 проверены переход 7→8, повтор runner и откат
8→7→8 с сохранением данных версии 7. Под ограниченной ролью проверены старый SQL
регистрации на схеме 8, обработка его намерения новым bootstrap, чтение остатка
и отказ прямой записи начисления. Полный набор Go-тестов и прогон с `-race`
прошли с отдельной БД и без пропусков.
