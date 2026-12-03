# PostgreSQL: подключение и данные

Backend хранит пользователей, компании, членство, сессии, аудит, агентов и scoped данные чата в PostgreSQL.
Поиск по знаниям локального AI CLI использует отдельный SQLite, к этой БД он не подключён.
Драйвер backend — pgx через стандартный `database/sql`.

## Локальная БД

Нужен PostgreSQL 15+ с доступом по сети или Unix socket: миграция 4 использует
`UNIQUE NULLS NOT DISTINCT`. SQL-тесты выполняются на PostgreSQL 18.3;
нижняя граница 15 определяется синтаксисом, отдельно на версии 15 не проверялась.
Для учебного запуска с установленным Docker из корня проекта:

```sh
docker run --name faq-postgres -e POSTGRES_USER=faq -e POSTGRES_PASSWORD=local-only -e POSTGRES_DB=faqbot -p 127.0.0.1:5432:5432 -v faq-postgres-data:/var/lib/postgresql -d postgres:18
docker exec faq-postgres pg_isready -U faq -d faqbot
```

Дождаться `accepting connections`. Пароль примера предназначен только локальной
БД; не использовать его на сервере. Данные сохраняются в именованном томе
`faq-postgres-data`, который переживает удаление контейнера. При повторном создании
контейнера подключать тот же том; переменные POSTGRES_* инициализируют только пустую БД.
Путь тома соответствует [официальному образу PostgreSQL 18](https://docs.docker.com/guides/postgresql/).
Повторный запуск существующего контейнера: `docker start faq-postgres` из любого каталога.
Существующую БД можно использовать вместо контейнера, указав собственный URL.

Из корня проекта перейти в `backend` и задать окружение:

```sh
cd backend
export DATABASE_URL='postgres://faq:local-only@127.0.0.1:5432/faqbot?sslmode=disable'
go run ./cmd/migrate
go run ./cmd/api
```

`sslmode=disable` подходит только для локальной БД. На стенде параметры TLS
задаются по настройкам сервера. Проверка из любого каталога с установленным `psql`
и тем же окружением:

```sh
psql "$DATABASE_URL" -c 'SELECT 1;'
psql "$DATABASE_URL" -c 'SELECT version, dirty FROM schema_migrations;'
```

После применения всех миграций ожидается `version=12`, `dirty=false`.
Для production следует разделить роли: migrator меняет схему, API выполняет
только нужные запросы к данным. Автоматического создания ролей в проекте нет.
Роли API достаточно `CONNECT` к БД, `USAGE` схемы, `SELECT, INSERT` для `users`,
`accounts`, `account_members` и `SELECT, INSERT, UPDATE, DELETE` для `sessions`.
Для `trial_bootstrap_intents` API нужен INSERT; SELECT для диагностики выполняется
отдельной ролью. Для выдачи trial роли API нужен EXECUTE функции `grant_trial_quota`.
SQL внутри функции читает намерение и создаёт начисление от имени владельца
миграций. Для чтения остатка API нужны SELECT на `quota_allocations` и
`quota_reservations`. HTTP-сводка также читает `quota_usage_events`.
Для `audit_events` нужны `SELECT, INSERT`: SELECT сравнивает повтор по ключу,
UPDATE/DELETE/TRUNCATE запрещены. Прав на изменение схемы и доступ к
`schema_migrations` API не требуется.
CRUD агентов также требует `SELECT, INSERT, UPDATE` для `agents` и
`agent_operations`, `INSERT` для `agent_cleanup_requests`. Удаление строк
этих таблиц API не требуется: DELETE агента сохраняет tombstone.
Для черновика виджета API нужны `SELECT (account_id, agent_id, draft)` и
`UPDATE (draft)` на `widget_configs`. Начальную конфигурацию создаёт триггер
после вставки агента.
Для обращений API читает `support_tickets` и четыре столбца
`support_ticket_history`. Создание и переход выполняются через функции миграции 12,
а история и аудит фиксируются в одной транзакции.
Кабинетному чату нужны `SELECT, INSERT` для `conversations`, `messages`
и `ai_requests`. Для защиты от одновременного удаления агента транзакция
записи берёт `FOR SHARE` на строке `agents` с уже выданным правом UPDATE.
Роли API также нужно EXECUTE функции `lock_chat_write`. Функция фиксирует
членство через `FOR SHARE` до завершения транзакции. Конкурентный отзыв
членства либо завершится первым и запись будет отклонена, либо дождётся commit
или rollback начавшейся записи. При приёме сообщения функция берёт
`FOR NO KEY UPDATE` на собственном диалоге, поэтому новые записи в одном
диалоге идут последовательно. Время сообщения задаётся SQL после получения
этой блокировки, порядок истории остаётся `created_at DESC, id DESC`.
SQL-выражение функции связывается с таблицами схемы на этапе миграции.
У PUBLIC нет EXECUTE, роли API не нужны права UPDATE на членство и диалоги.
UUID создаёт Go, последовательности и расширения PostgreSQL миграция не использует.
Готовый SQL и проверка прав находятся в [инструкции наката миграций](MIGRATIONS.md).
В ней используется схема `public`: мигратор и API должны видеть одни таблицы
через одинаковый `search_path`. Прикладные запросы не содержат имён схем.

## Какие данные хранятся

| Таблица | Данные |
| --- | --- |
| `users` | Внутренний UUID и уникальный `auth_subject` Supabase, время создания |
| `accounts` | Компания с UUID и временем создания |
| `account_members` | Связь пользователя с компанией, `owner`/`admin`, `audit_read` |
| `sessions` | SHA-256 хеш токена, CSRF, user/account, сроки absolute/idle, отзыв |
| `audit_events` | Внутренний журнал с серверным ключом, scope, actor, объектом, исходом и безопасными metadata |
| `agents` | Account FK, уникальный public ID, name/website/description, статусы, revisions и tombstone |
| `widget_configs` | Черновик и опубликованный снимок настроек виджета агента |
| `support_tickets` | Обращение компании с категорией, описанием и необязательной ссылкой на её агента |
| `support_ticket_history` | Статусы, позиции в истории, время, инициатор и хеш ключа повтора |
| `platform_support_operators` | Полномочие поддержки по внутреннему ID пользователя и время выдачи |
| `conversations` | Account+agent и ровно один visitor/member; для кабинетного создания хранится хеш ключа |
| `messages` | Scoped вопрос, ответ и шесть состояний обработки |
| `message_sources` | Snapshot источника с composite FK к своему сообщению |
| `ai_requests` | Scoped ключ, SHA-256 значимого payload, состояние и terminal result |
| `trial_bootstrap_intents` | Одна pending-запись на новую компанию; account_id — PK/FK, created_at; без лимита и баланса |
| `quota_packages` | Идентификатор, название, размер и необязательный срок доступности пакета |
| `package_requests` | Заявка компании с инициатором, датой, сохранённым размером пакета и ключом повтора |
| `platform_package_managers` | Полномочие решать заявки по внутреннему ID пользователя и время выдачи |
| `package_request_decisions` | Решение, инициатор и компания сессии, время, основание, хеш ключа и связь с начислением |
| `quota_allocations` | Trial или купленное начисление с сохранённым числом обращений, компанией и сроком |
| `quota_reservations` | Резерв запроса из начисления той же компании, время, дедлайн и состояние |
| `quota_usage_events` | Уникальная операция расхода с датой, связанная со списанным резервом |
| `agent_operations` | Ключи идемпотентности, хеш payload и сохранённый результат CRUD |
| `agent_cleanup_requests` | Одна pending-заявка очистки на удалённого агента |
| `schema_migrations` | Версия схемы и признак незавершённого применения |

Email, пароль и токены Supabase backend не сохраняет.
При первом успешном входе пользователь, компания и роль владельца создаются
в одной транзакции вместе с намерением и начислением trial. Повтор по тому
же идентификатору Supabase не создаёт вторую компанию. Текущий SQL выбирает первое членство
по ID компании; переключения компаний через API нет. Удалённое членство не
восстанавливается автоматически. У предварительной сессии user_id и account_id равны NULL.
Старые компании при обновлении не получают намерений автоматически.
Порядок версий и проверка состава поставки — в [MIGRATIONS.md](MIGRATIONS.md).
Истёкшие и отозванные сессии очищаются при выдаче следующей сессии, фонового уборщика нет.

## Соединения и транзакции

`*sql.DB` — пул соединений, безопасный для параллельных запросов. Максимум открытых
соединений 25, свободных 10; срок соединения 5m, простой 1m. Подключение и проверка связи ограничены
5s. На сервере задаются `statement_timeout=5s` и `idle_in_transaction_session_timeout=5s`.
Это константы реализации, отдельных переменных окружения для них нет.

`db.WithTx` создаёт контекст до 5s, начинает транзакцию, вызывает callback и делает
commit при успехе. При ошибке или panic выполняется rollback. Сам контекст не
останавливает произвольный Go-код: SQL должен использовать переданный context.
Сетевой вызов Supabase выполняется вне SQL-транзакции.

`db.WrapError` сохраняет причину для `errors.Is/As`, но возвращает безопасный текст
без SQL, паролей и пользовательских данных. Раскрытый `Unwrap` не логируется.

## SQL-тесты

Тестам нужна **отдельная** БД: они создают схемы и таблицы. Для локального контейнера
из любого каталога создать её один раз:

```sh
docker exec faq-postgres createdb -U faq faqbot_test
```

Из `backend`:

```sh
export TEST_DATABASE_URL='postgres://faq:local-only@127.0.0.1:5432/faqbot_test?sslmode=disable'
go test -count=1 -v ./...
```

Тесты сами готовят необходимые схемы, предварительный migrate в тестовую БД не
требуется. Без TEST_DATABASE_URL SQL-проверки пропускаются; это не проверка БД.
Для проверки прав журнала и регистрации дополнительно задаётся `TEST_AUDIT_ROLE`: имя заранее
созданной отдельной роли NOLOGIN без SUPERUSER, CREATEDB, CREATEROLE, REPLICATION,
BYPASSRLS, владения таблицами и прав DDL. Роль не должна наследовать расширенные
права. В отдельной локальной тестовой БД администратор может подготовить её так
(имена роли подключения и тестовой роли заменить своими):

```sql
CREATE ROLE audit_test_writer NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
GRANT audit_test_writer TO test_database_user;
```

После этого из `backend`:

```sh
export TEST_AUDIT_ROLE='audit_test_writer'
go test -count=1 -v ./internal/migration -run '^Test((AuditSQL|Registration)RestrictedRole|ConversationMembershipTriggerRestrictedRole)$'
```

Пользователю `TEST_DATABASE_URL` нужны права создания изолированных схем,
выдачи GRANT на свои схемы и таблицы и выполнения SET ROLE в тестовую роль.
Тест выдаёт только USAGE текущей схемы и SELECT/INSERT на audit_events,
переключает роль через SET LOCAL ROLE и проверяет настоящий INSERT, повтор,
SELECT и запреты UPDATE/DELETE/TRUNCATE с SQLSTATE 42501. Схема и её grants
удаляются при очистке. Глобальные роли тесты и приложение не создают.
Без `TEST_AUDIT_ROLE` явно пропускаются `TestAuditSQLRestrictedRole`,
`TestConversationMembershipTriggerRestrictedRole` и `TestRegistrationRestrictedRole`.
Проверка trigger членства использует эту же ограниченную роль; для проверки
подмены таблицы ей нужен TEMP в отдельной тестовой БД. Приложению TEMP не требуется.
Остальным SQL-тестам эта переменная и CREATEROLE не нужны. Пропуск проверки роли
не подтверждает права.

Для проверки SQL-прав поддержки задайте `TEST_SUPPORT_ROLE`. Роль должна быть
`NOLOGIN NOINHERIT` без привилегий администратора и начальных прав на тестовую
схему. Пользователь из `TEST_DATABASE_URL` должен иметь право `SET ROLE`.
В той же отдельной тестовой БД администратор может выполнить:

```sql
CREATE ROLE support_test_api NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
GRANT support_test_api TO test_database_user;
```

```sh
export TEST_SUPPORT_ROLE='support_test_api'
go test -count=1 -v ./internal/migration -run '^TestSupportRestrictedSQLRole$'
```

Без этой переменной тест пропускается. Тест выдаёт права в своей схеме и
проверяет вызов функций, чтение истории, запись аудита и запреты прямой записи.

При неверном URL проверить адрес и порт, роль, пароль, TLS и доступность сервера.
При `dirty=true` использовать [инструкцию миграций](MIGRATIONS.md), а не менять
версию наугад.

Аудит и бизнес-изменение записываются одной транзакцией вызывающего сервиса.
Ссылка на компанию не каскадная, actor и объект сохраняются как идентификаторы
без каскадного удаления. Подробнее — [AUDIT.md](AUDIT.md).

Проверка `TestRegistrationRestrictedRole` использует ту же ограниченную NOLOGIN-роль
в отдельной схеме. Под ней выполняются bootstrap, повтор и чтение сессии;
для намерений выдан INSERT. Старый bootstrap совместим со схемой 8 с этими
правами. Новый bootstrap выдаёт trial через `grant_trial_quota`. Отзыв INSERT
на намерение вызывает 42501 и откат регистрации. Проверка остатка выполняется
под API с SELECT на начисления и резервы.

## Агенты и диалоги

[Миграция 3](../backend/migrations/000003_agents.up.sql) добавляет агента одной
компании; публичный ID уникален глобально, не секретен и не переиспользуется
другим агентом при сохранённой tombstone записи. `website` и `description` — обычный текст, пустое
значение допустимо. `status` — draft/published/deleted. Deleted требует
`deleted_at`, остальные состояния запрещают его; timestamp не раньше создания.
Partial index исключает tombstones из обычного списка. Потребитель обязан сам
фильтровать tombstones и отклонять публичные сессии удалённого агента: миграция
сама не реализует HTTP CRUD, завершение сессий и очистку данных. CRUD агентов и кабинетный чат фильтруют tombstones. Публичный виджет пока не подключён.

Настройки представлены явным `public_sources_enabled`, без произвольного JSON.
`revision` нужен для If-Match, knowledge/active_knowledge и config/published_config
разделяют редактируемую и доступную версию. Active не превышает knowledge,
published_config не превышает config; опубликованный агент требует ненулевые
active/published версии. Это локальные структурные инварианты. CRUD агентов
атомарно повышает revision при PATCH/DELETE; knowledge/config revisions и
управление snapshots относятся к последующим сервисам. Одно произвольное UPDATE
само по себе их не обеспечивает. WidgetConfig/media имеют
REST-схемы, но SQL-хранилище полного оформления сюда не входит.

[Миграция 4](../backend/migrations/000004_conversations.up.sql) связывает каждый
диалог с account+agent. Visitor ID — доверенный серверный идентификатор, не login
и не произвольная browser history. Member ID — исторический внутренний user UUID. Trigger проверяет членство
в той же компании при INSERT и изменении member_id/account_id; `visitor_id` и `member_id` взаимоисключающие. Messages ссылаются
на полный scope диалога, sources — на scope сообщения. `document_id/version`
источника — snapshot; таблицы documents пока нет, FK принадлежности документа
здесь отсутствует. Перед выдачей источника будущий сервис обязан проверить
account/agent документа, актуальную версию, tombstone и public visibility.
Текст источника и вопроса не являются audit metadata.

Messages и AI requests допускают accepted/generating/completed/no_answer/failed/
cancelled. У messages ответ существует только в completed/no_answer. У requests
terminal result обязателен только в четырёх terminal состояниях, является JSON
object и содержит `status`, равный state. SQL не проверяет весь REST DTO результата
и не синхронизирует messages.status с ai_requests.state: это будущая транзакция
ChatService. Таблицы не реализуют автомат переходов и неизменяемость terminal
состояния. Передавать arbitrary JSON из браузера как result нельзя.

`ai_requests_scope_key` использует NULLS NOT DISTINCT для
account+agent+visitor/member+operation+key; NULL не обходит уникальность.
Widget операция требует visitor, test операция — member. Conversation/actor и
request/message соединены составными FK. И репозиторий
[AIRequests.CreateOrRead](../backend/internal/repository/ai_request.go), и
кабинетный приём используют INSERT ON CONFLICT DO NOTHING, затем SELECT по
тому же ключу в транзакции READ COMMITTED. Хешируется JSON пары
`conversation_id` и точного текста `message`. Повтор с новыми candidate ID
возвращает исходные operation/message ID, state и result. Другой payload даёт
конфликт. Stream в хеш не входит.

Кабинетный путь создаёт сообщение одним SQL-выражением вместе с новым
`ai_requests`. Если ключ уже занят, новое сообщение не записывается.
[Миграция 7](../backend/migrations/000007_chat_conversation_keys.up.sql)
добавляет nullable SHA-256 хеш ключа создания диалога и частичный уникальный
индекс по компании, агенту, пользователю и хешу. У прежних диалогов это
поле остаётся NULL. Down удаляет хеши ключей, индекс и функцию блокировки, сохраняя диалоги,
сообщения и операции приёма. Внутренний сервис умеет резервировать обращение
и сохранять исход вызова адаптера. Списание обновляет резерв, сообщение и
операцию запроса и добавляет одну запись расхода в общей транзакции.
Восстановление использует индекс по дедлайну активных резервов. Затем оно
проверяет дедлайн и состояние заново под блокировкой компании.
Исполнение запросов к модели через HTTP и срок хранения replay относятся к
следующим этапам.

SQL-тесты проверяют
чистую установку, upgrade 2→3→4, repeat, down 4→2→4 с сохранением identity/audit,
чужие связи, NULL scope, конфликт hash и конкурентный INSERT с реальной
блокировкой, подтверждённой `pg_blocking_pids`.


У conversation нет постоянного FK на account_members: отзыв членства удаляет
действующие sessions по существующему CASCADE, но сохраняет conversation,
messages и ai_requests как историю. UUID actor в старом диалоге не доказывает
текущие полномочия. Новая member conversation после отзыва запрещена, а текущее
право на чтение истории и повтор заново проверяется через сессию и SQL.
Composite request→conversation actor FK и visitor/member XOR сохраняются.

Trigger check_conversation_member берёт FOR KEY SHARE при проверке membership,
чтобы создание диалога и одновременный отзыв не обходили проверку. Он выполняется
как SECURITY DEFINER владельца миграций с search_path pg_catalog,pg_temp и
обращается только к account_members из trusted TG_TABLE_SCHEMA через quoted
qualification. У PUBLIC отозван EXECUTE; API не получает UPDATE membership ради
этого чтения. SQL regression использует роль с SELECT membership/INSERT
conversations, без UPDATE/прямого EXECUTE, и проверяет невозможность подмены
account_members через временную таблицу. Down версии 4 удаляет и trigger function.

CreateOrRead явно задаёт SET TRANSACTION ISOLATION LEVEL READ COMMITTED до
первого обращения к данным. Конкурентный replay проверяется также при session
default repeatable read. Name и message требуют символ вне полного Unicode
White_Space, совпадающего с Go strings.TrimSpace. SQL btrim с явным набором
символов и cross-engine regexp в OpenAPI отвергают пробельные строки, сохраняя
исходные пробелы внутри содержательного текста и значимый payload.

## Резервирование обращений

`repository.Quota.Reserve` в READ COMMITTED берёт транзакционную
`pg_advisory_xact_lock` по хешу UUID компании. После блокировки проверяет пару
компания/ID запроса и наличие резерва. Оператор вставки получает одно значение
часов PostgreSQL для срока начисления, начала и дедлайна резерва. Для нового
запроса в состоянии `accepted` берётся доступное действующее
начисление. Порядок — trial, затем бессрочные начисления по времени выдачи и ID.
Чтение остатка и выбор начисления используют одну формулу. Активный резерв
занимает обращение до фиксации исхода, включая время после дедлайна.

Роль будущего исполнителя использует SELECT для `ai_requests`,
`quota_allocations` и `quota_reservations`, а также INSERT для
`quota_reservations`. Блокировка работает без UPDATE на `accounts`. Выдача
прав описана для подключения исполнителя. Тест конкуренции проверяет
этот набор прав при заданной `TEST_AUDIT_ROLE`. Текущие HTTP-маршруты
резервирование не вызывают.

## Replay и удаление агентов

[Миграция 5](../backend/migrations/000005_agent_operations.up.sql) добавляет
agent_operations и agent_cleanup_requests, не меняя миграции 1–4. Уникальный ключ
операции — account_id+actor_id+operation+resource+key_hash. В БД сохраняется
SHA-256 ключа и payload, серверный UUID операции и исходный JSON результата.
Create использует пустой resource, update/delete — UUID агента. READ COMMITTED,
INSERT ON CONFLICT и scoped SELECT FOR UPDATE сериализуют конкурентный replay.
Сервис завершает запись только вместе с изменением и аудитом; rollback не оставляет
незавершённой replay записи. Результат — внутренние данные, не browser input.

agent_cleanup_requests ссылается составным FK на точную delete operation: UUID,
account, operation=delete и resource=agent UUID. Отдельный account+agent FK
сохраняет принадлежность агента. Generated operation/resource нельзя подменить. Статус пока
только pending; уникальность account+agent исключает вторую заявку. Ошибка вставки
отменяет tombstone, audit и replay. Это durable заявка без worker; CASCADE,
физическая очистка и назначенная retention политика отсутствуют. Replay результат
может содержать прежнюю версию агента после нового редактирования/удаления;
он доступен только тому же actor после новой проверки текущего membership.

## Заявки на пакеты

[Миграция 9](../backend/migrations/000009_package_requests.up.sql) добавляет
`quota_packages.available_until`. NULL означает доступность без срока.
Репозиторий сверяет срок с часами БД при чтении каталога и подаче новой заявки.
Запись `package_requests` сохраняет исходные дату и размер пакета. Первичный
ключ заявки одновременно служит ID операции в журнале. Уникальное ограничение
по компании, инициатору и хешу ключа хранит идемпотентность POST.
Транзакционная advisory-блокировка сериализует операции с этим ключом перед
чтением повтора. Повтор возвращает исходные данные, даже если пакет изменился
или заявка уже отменена.

Отмена использует `cancel_package_request` со scope по компании и условием
`status = 'pending'`. Сервис фиксирует изменение и событие аудита в одной
транзакции. Права роли API приведены в [MIGRATIONS.md](MIGRATIONS.md#права-api-после-миграции).

[Миграция 10](../backend/migrations/000010_package_decisions.up.sql)
связывает решение с терминальной заявкой внешним ключом по ID и статусу.
Начисление привязано к заявке по ID, компании, пакету и числу обращений.
Одна заявка может иметь только одно решение и одно начисление. Взаимные
внешние ключи требуют соответствия начисления и одобренного решения к моменту
commit. Существующие заявки и начисления сохраняются. Решение хранит
SHA-256 ключа повтора, уникальный для инициатора в пределах этого маршрута.


## Проверка прав контактных заявок

Для `TestVisitorContactHTTP` задайте `TEST_DATABASE_URL` отдельной тестовой
базы. Чтобы проверить права ограниченного API, создайте роль NOLOGIN без
привилегий и разрешите тестовому пользователю выполнить SET ROLE на неё.
Передайте её имя в `TEST_VISITOR_CONTACT_ROLE`. Тест выдаёт права на объекты
в собственной временной схеме и проверяет, что роль не может обновить email
напрямую. Тест без этой переменной использует роль владельца тестовой схемы.
