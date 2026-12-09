# REST-контракт FAQ Bot

[openapi.yaml](openapi.yaml) версии `1.0.0-draft.4` описывает кабинет, виджет и
партнёрское подключение. [health.openapi.yaml](health.openapi.yaml) описывает
реальные проверки процесса. `x-implementation-status: implemented` отмечает
работающие маршруты Auth, CRUD агентов, черновика настроек виджета, тестового чата и пакетов. `planned` отмечает проектируемые операции. Полный список маршрутов
приведён в [HTTP.md](../docs/HTTP.md).

[Fixtures](fixtures/identities.json) содержат только синтетические данные: две
компании, два агента первой компании, success/forbidden/empty/failure и шаги
пользовательских сценариев. Public ID не даёт кабинетных прав. Account и tenant
обозначают компанию, project — агента. Кабинетная cookie, visitor token и
partner signature имеют разные полномочия. Actor/account/agent выводятся из
проверенного серверного контекста, история чата загружается сервером.

Поля DTO обязательны, кроме явно необязательных параметров. Nullable поля
передаются как `null`; пустые списки — `[]`. `website` и `description` агента
обязательны в JSON и допускают пустую строку. SQL хранит их без потерь.
Cursor непрозрачен, привязан к scope, фильтрам и сортировке; последняя страница
имеет `next_cursor: null`. `If-Match` содержит quoted revision из ETag;
устаревшая версия даёт 412. Изменение знания и оформления повышает разные
revisions; active/published snapshots могут отставать от draft.

Бизнес-idempotency исключает Auth и первичную анонимную выдачу widget session.
До bootstrap visitor actor ещё не существует; ответы с bearer token не
кешируются и не выдаются повторно по бизнес-ключу. Partner signature policy
по-прежнему требует BE-055. Для чата scope ключа —
account+agent+visitor/member+operation. SHA-256 включает `conversation_id` и
точный текст `message`; сгенерированные сервером ID и транспортный `stream`
не меняют смысл операции. Кабинетный POST сохраняет сообщение и AI request в
одной транзакции. Ключ с исходным payload возвращает те же ID и состояние.
При `accepted` или `generating` ответ содержит 202 ChatOperation и Retry-After.
При наличии терминального ответа возвращается сохранённый результат. Другой
текст или диалог с тем же ключом даёт 409. Вызов модели пока не подключён.

Кабинетные списки показывают только диалоги текущего пользователя у выбранного
агента и сообщения его собственного диалога. Предел страницы 1–100, по умолчанию
20. HMAC-курсор привязан к пользователю, компании, виду списка и ID родительского
ресурса. Чужой ресурс и удалённый агент дают 404. POST создания диалога
принимает пустое тело и повторно выдаёт диалог с теми же ID и временем по
ключу в пределах компании, пользователя и агента.

Auth проверяет тело до 4096 байт, email до 254 байт, пароль 1–1024 байта UTF-8.
`x-maxBytes`/`x-maxBodyBytes` фиксируют эти правила: стандартный `maxLength`
считает символы и сам не проверяет байты. Email проверяет Go `net/mail` без
display name. Неверный входной Request-ID заменяется; ответ всегда содержит
ASCII ID `[A-Za-z0-9_-]{1,80}`. Origin/CSRF, cookie, 405/Allow и HEAD проверяются
через настоящий локальный HTTP server; logout принимает и предварительную сессию.

Числовые лимиты проектируемых операций, MIME/ranges оформления и значения
fixtures остаются предложениями для review. Они не утверждают продуктовую
политику. Исключения — реальные ограничения Auth и структурные SQL-инварианты.
Срок replay/retention требует SRE-027, trial/charge/no-answer/test/Coverage и
возврат обращений — BE-029, ручные grants — SRE-028. Подпись, nonce и clock skew
партнёра требуют BE-055. Политика контактных заявок зафиксирована
в [BE-058](../docs/VISITOR_CONTACT_REQUESTS.md). Примеры отказа, границ доступа
и истечения срока доступа к email иллюстрируют контракт. Поведение виджета,
проверки сессии, прав доступа и очистки проверяются в BE-051/052.
Онлайн-оплаты нет, баланс измеряется обращениями компании. Support ticket
адресуется платформе, contact request — компании. Public sources содержат только
разрешённые excerpts/locators; исходные файлы и storage keys не передаются.

Из `backend`: `go test ./internal/handlers/... ./internal/repository ./internal/migration`.
Для SQL нужна отдельная `TEST_DATABASE_URL`, для audit-role проверки —
`TEST_AUDIT_ROLE`; инструкции — [DATABASE.md](../docs/DATABASE.md#sql-тесты).
Тесты проверяют refs, схемы, request/response/flow fixtures, DTO JSON parity,
реальные health/Auth и scoped SQL. `NoopAuthenticationFunc` в fixture validation
проверяет формат, но не runtime RBAC. Сценарии Playwright для агентов
и истории диалогов прошли против Go API на ревизии `28649aa` и PostgreSQL.
Подтверждение владельца контракта, проверка облачного Supabase без писем
и межсервисная приёмка G01 остаются открытыми.


Кабинетные mutations требуют cookie, Origin и X-CSRF-Token. У feedback
кабинетная security branch задаёт AND cookie+CSRF+Origin, альтернативная
WidgetSession не требует кабинетных headers. Чувствительные JSON responses
содержат обязательный Cache-Control: no-store. If-Match принимает только всю
ревизию в кавычках от 1 до 9223372036854775807. Текст сообщения в кабинете
не может содержать NUL.

Проектируемый GET /api/v1/widget/messages возвращает MessagePage собственного
conversation из WidgetSession. Допускаются только limit/cursor; account/agent/
conversation и browser history не задают scope. Extension
x-reject-unknown-query-parameters фиксирует запрет остальных query параметров.
Он проверяется fixture validator; runtime endpoint пока отсутствует.

flows.json — независимые примеры состояний, а не полный последовательный запуск.
[scenarios.json](fixtures/scenarios.json) связывает canonical request/response
примеры четырёх веток: owner knowledge/publish, visitor no-answer/contact,
support/manual packages и partner bootstrap. [identities.json](fixtures/identities.json)
задаёт известные account/agent/resource связи. Тесты проверяют route/body IDs,
tenant/agent связи и continuity identity/revisions; это форматные примеры,
не доказательство runtime RBAC, signature protocol или продуктовой оркестрации.
Name/message отвергают весь набор Unicode White_Space-only; содержательный текст
не нормализуется, значимые пробелы сохраняются.

CRUD агентов реализован для owner/admin текущей компании: create/list/get/update/delete.
PATCH требует всю тройку полей и quoted If-Match; missing/null и неизвестные поля
отклоняются. Общий технический body guard POST/PATCH — 1048576 байт UTF-8.
Name измеряется в Unicode символах; website/description — обычный текст, без
сетевого чтения. Scope SQL — account+UUID, public_id не заменяет UUID кабинета.

Idempotency-Key для агентов обязателен; scope account+actor+operation+resource.
PATCH включает If-Match в hash и читает replay до stale revision. Все повторы
заново проверяют Session/membership/роль. DELETE не требует If-Match и возвращает
202 Job pending только после tombstone+audit+durable cleanup request. Worker
очистки отсутствует. Новый ключ DELETE tombstone даёт 404. GET cross-site запрещён;
mutations требуют точный Origin и constant-time CSRF. Пределы limit — реальные
1..100/default20; HMAC cursor привязан к account/resource/sort и общему AGENT_CURSOR_KEY.
Проверки двух tenant и rollback выполняются через настоящий router и PostgreSQL;
fixtures сами по себе остаются проверкой формата, а внешняя consumer/G приёмка pending.

Строки агента с NUL и JSON с непарными UTF-16 surrogate escapes отклоняются
с 400 до SQL. Корректные surrogate pairs, literal U+FFFD и исходный Unicode
сохраняются без нормализации. DELETE проверяет фактическое пустое тело, включая chunked.

## Заявки на пакеты

Tenant-маршруты каталога, баланса и заявок отмечены как `implemented`.
Каталог доступен участнику компании, баланс и заявки — её владельцу или
администратору. POST и DELETE требуют Origin и CSRF. POST также требует
Idempotency-Key и повторяет исходный ответ 201 при том же ключе и пакете.
DELETE возвращает сохранённую заявку `cancelled` с 200. PATCH в platform scope
реализован для проверенного `platform_package_manage` с cookie, Origin, CSRF
и Idempotency-Key. Основание описано в `PackageDecisionBasis`. Точный повтор
того же пользователя возвращает `replayed: true`. Компания берётся из заявки.
В фикстурах `platform_package_scope` описывает платформенного оператора другой
компании. Тесты HTTP проверяют полномочие и область на PostgreSQL.
