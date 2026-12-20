# Настройки виджета

## API

Кабинетная сессия должна принадлежать `owner` или `admin`. Компания и агент
определяются по сессии и `{id}`; `account_id`, actor и роль в теле запроса не
принимаются. При чтении и при операции с новым ключом удалённый или чужой агент
возвращает `404`. Повтор сохранённой операции под тем же проверенным
пользователем возвращает исходный ответ.

`GET /api/v1/agents/{id}/widget-settings` возвращает draft и quoted ETag:

```http
ETag: "1"
```

```json
{
  "config_revision": 1,
  "published_config_revision": 0,
  "draft": {
    "schema_version": 1,
    "name": "Помощник",
    "avatar_asset_id": null,
    "greeting": "Чем помочь?",
    "primary_color": "#2563EB",
    "background_color": "#FFFFFF",
    "message_color": "#EFF6FF",
    "text_color": "#111827",
    "font_family": "system",
    "font_size": 16,
    "radius": 16,
    "button_shape": "circle",
    "position": "bottom_right",
    "offset_x": 24,
    "offset_y": 24,
    "icon_id": "chat",
    "placeholder": "Введите вопрос",
    "button_label": "Открыть чат"
  }
}
```

`PATCH /api/v1/agents/{id}/widget-settings` заменяет весь draft. Передаются
`If-Match` с ETag, `Idempotency-Key`, Origin и CSRF. Тело обязательно содержит
все поля `widget_config v1`; неизвестные поля, дубликаты, неверные типы,
значения и пределы длины отклоняются. URL- и HTML-похожие строки разрешены как
обычный текст; потребитель обязан выводить их экранированно. Тело запроса —
объект `draft` из ответа GET, без внешнего объекта `WidgetSettings`.

```http
If-Match: "1"
Idempotency-Key: widget-save-001
Content-Type: application/json
```

С успешным ответом возвращаются новый draft и ETag. Если данные не изменились,
`config_revision` остаётся прежней. Stale revision возвращает `412
revision_conflict`; повтор того же ключа с другим payload возвращает `409
idempotency_conflict`. Ключ привязан к пользователю, компании и агенту.
В повторе должны совпадать действие, исходный If-Match и тело. PATCH и reset
используют общее пространство ключей. После новой проверки полномочий точный
повтор возвращает сохранённый результат и исходный ETag даже при более новой
текущей ревизии.

`POST /api/v1/agents/{id}/widget-settings/reset` принимает те же заголовки и
пустое тело. Reset ставит серверные defaults только в draft. Он не меняет
knowledge revisions, права агента и published snapshot. Если draft уже равен
defaults, revision не повышается.

Изменение draft повышает `config_revision` ровно на один. `published_config_revision`
и опубликованный snapshot не меняются. Снимок обновляется при [публикации бота](BACKEND.md).

## Хранение и права

Миграция 000011 хранит draft и published snapshot в `widget_configs`; revision
счётчики остаются в `agents`. У новых агентов конфигурация defaults создаётся
trigger-функцией в той же транзакции. Она работает с правами владельца миграции,
а `EXECUTE` для `PUBLIC` отозван.

Для работы с черновиком роли API нужны следующие права:

```sql
GRANT SELECT (account_id, agent_id, draft) ON public.widget_configs TO api_role;
GRANT UPDATE (draft) ON public.widget_configs TO api_role;
```

Публичная сессия требует `SELECT (published)`, публикация требует
`UPDATE (published)`. Роль не должна получать `INSERT`, `DELETE` или `TRUNCATE` на `widget_configs`.
Существующие права API на `agents` нужны для scoped чтения и CAS config revision.
Существующие `SELECT, INSERT, UPDATE` на `agent_operations` используются для
операции `widget_settings`, replay и сохранения результата. Отдельная таблица
идемпотентности не добавляется.

Проверять доступы под отдельной NOLOGIN ролью без наследуемых широких прав.
Тест `TestWidgetConfigRestrictedRoleGrants` подтверждает чтение и изменение
draft, отказ в чтении `published` и отказ в прямой вставке конфигурации.
