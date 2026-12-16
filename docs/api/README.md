# API reference

Публичные методы учебного шлюза. Интерактивной песочницы и отдельного сайта документации нет: примеры ниже проверяются тестом на то, что путь есть в коде.

Это API библиотечного прототипа из `gateway/`; его контракт сохранён в [schema/prototype.openapi.yaml](../../schema/prototype.openapi.yaml). Целевой публичный контракт foundation и генератор описаны в [архитектурных контрактах](../architecture/contracts.md). `services/gateway` подключает data-plane HTTP-handler в явном [режиме prototype](../gateway-prototype.md); management/abuse и остальные неподключённые маршруты в этом режиме возвращают 501.

## Аутентификация

```bash
curl -H "Authorization: Bearer $KEY" "$BASE/v1/key"
```

Тот же ключ можно передать заголовком `x-api-key`.

## GET /v1/models

Список без ключа. Ответ кэшируется по `ETag`. Поля: id, name, context_length, pricing.

```bash
curl -D - "$BASE/v1/models"
```

## GET /v1/models/{id}/endpoints

Эндпоинты модели, включая выключенные. Нужен ключ.

```bash
curl -H "Authorization: Bearer $KEY" "$BASE/v1/models/gpt/endpoints"
```

## POST /v1/chat/completions

Без стрима возвращает один JSON. `stream: true` отдаёт SSE и завершает строкой `data: [DONE]`.

Tool calling принимает `tools`, `tool_choice` (`auto`, `none`, `required` или именованную функцию), `parallel_tool_calls` и историю `assistant.tool_calls` / `role: tool`. Аргументы возвращаются строкой JSON; результаты инструмента передаются с исходным `tool_call_id`. Для SSE индексы `delta.tool_calls[].index` сохраняются между фрагментами, финальный `finish_reason` — `tool_calls`. `stream_options.include_usage` включает последний chunk с usage.

Нужны настроенный `Service.Chat` и эндпоинт с `Tools: true`. [Настройка, ограничения провайдеров и проверки клиентов](../zadachi/ID24_API-58.md).

Для обычного JSON повтор с тем же `Idempotency-Key` и тем же телом не вызывает провайдера второй раз. Пока первый ещё идёт либо ключ использован для другого тела, возвращается 400 `invalid_request`. Законченный SSE не сохраняется для replay.

`model` может быть `@preset/имя` или `auto`. Суффиксы `:free`, `:nitro`, `:floor`, `:online`, `:thinking` меняют выбор эндпоинта. Объект `provider` принимает order, only, ignore, allow_fallbacks, sort, max_price, data_collection, require_parameters, quantizations.

```bash
curl -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{"model":"gpt","messages":[{"role":"user","content":"привет"}]}' \
  "$BASE/v1/chat/completions"
```

```python
from neurogateway.client import Client
print(Client("http://localhost:8080", "key").chat_payload("gpt", [{"role": "user", "content": "привет"}]))
```

```javascript
import { chatPayload } from "./client.mjs";
console.log(chatPayload("gpt", [{ role: "user", content: "привет" }]));
```

## GET /v1/generation?id=

Модель, провайдер, число попыток и причина выбора. Чужой аккаунт эту запись не видит. ClickHouse здесь нет, запись лежит в памяти процесса.

## POST /v1/keys, GET /v1/keys, DELETE /v1/keys/{id}

Только management-ключ. Секрет возвращается в ответе создания и больше не хранится.

## Ошибки

Тело `{"error":{"message","type","code","param"}}`. 401 invalid_api_key, 402 insufficient_balance, 403 forbidden или moderation, 404 model_not_found, 408 timeout, 429 rate_limit, 502 provider_error, 503 no_available_provider.

## Лимиты

Заголовки `x-ratelimit-limit-requests`, `x-ratelimit-remaining-requests`, `x-ratelimit-reset-requests`. При 429 есть `retry-after`. Уровень аккаунта виден в GET /v1/key.
