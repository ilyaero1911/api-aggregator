# Локальный Gateway с mock upstream

`services/gateway` имеет два режима: foundation (по умолчанию, бизнес-методы 501) и явный prototype с HTTP-handler из `gateway/`. Prototype соединяет auth → routing → OpenAI-совместимый HTTP upstream → capture, JSON/SSE, response cache, Idem и Generations. Деньги, ключи и результаты находятся в памяти и сбрасываются после перезапуска. PostgreSQL, durable outbox, платёжный контур и Anthropic ingress ещё не подключены.

В первом терминале запустите mock:

```sh
go run ./services/mock-provider
```

Во втором — Gateway. Ключ ниже является публичным тестовым значением для локального стенда:

```sh
GATEWAY_MODE=prototype GATEWAY_API_KEY=local-client-key go run ./services/gateway
```

```sh
curl --fail http://127.0.0.1:8080/v1/chat/completions \
  -H 'Authorization: Bearer local-client-key' -H 'Content-Type: application/json' \
  -d '{"model":"mock/chat","messages":[{"role":"user","content":"synthetic local test"}]}'
```

Для SSE добавьте `"stream":true`; для последнего usage-чанка — `"stream_options":{"include_usage":true}`. Mock возвращает синтетический текст и не вызывает внешнюю модель. Tool calling в библиотеках проверяется отдельными fixtures; стандартный mock отвечает текстом и не выполняет инструменты.

| Переменная | Значение по умолчанию / назначение |
|---|---|
| GATEWAY_MODE | foundation; prototype включает локальный HTTP-путь |
| GATEWAY_API_KEY | Обязательна для prototype, используется только для auth клиента |
| BIND_ADDRESS / PORT | 127.0.0.1 / 8080 |
| GATEWAY_UPSTREAM_URL | http://127.0.0.1:8089/v1; доверенный base URL из конфигурации процесса |
| GATEWAY_UPSTREAM_API_KEY | local-mock; отдельный ключ upstream, не берётся из входящего Authorization |
| GATEWAY_MODEL | mock/chat; одна настроенная модель |
| GATEWAY_BODY_LIMIT | 1048576 байт |
| GATEWAY_INITIAL_BALANCE | 10000000 внутренних единиц для local-prototype; 1000000 = 1 рубль |

Обычная генерация использует существующий фиксированный hold/capture 10000 единиц, cache hit — 1 единицу; это модель прототипа, не production-тарификация по токенам. Для обычного JSON-ответа `Idempotency-Key` повторяет результат без нового вызова и списания; другое тело с тем же ключом получает 400. Законченный SSE не сохраняется для replay. `cache:true` либо temperature=0 включает кэш текстового ответа внутри аккаунта. Stream и tool conversations обходят его.

Подключены chat/completions, models, model endpoints, generation, key, healthz, readyz и metrics. Responses, Messages, embeddings/rerank, management, abuse и другие маршруты возвращают 501. SIGINT/SIGTERM отменяют HTTP-контексты и запускают ограниченное по времени завершение сервера. Выполнение SLO и сохранность usage после рестарта этим режимом не подтверждаются.

## Проверки SDK

Для отдельно установленных официальных SDK предусмотрены optional smoke scripts: `python sdk/python/check_runtime.py` и `node sdk/ts/check-runtime.mjs`. Они используют локальные значения из примеров выше; другой адрес/ключ задаются GATEWAY_TEST_BASE и GATEWAY_TEST_KEY. Эти скрипты требуют пакет `openai` в соответствующем Python/Node окружении и не входят в базовый Go toolchain. Для Node можно задать SDK_PACKAGES абсолютным путём к внешнему package.json с установленным SDK, сохранив зависимости вне репозитория.

13.12.2026 собранные бинарники gateway и mock-provider проверены на loopback официальными OpenAI Python **3.68.0** и JavaScript **7.74.0**: JSON и SSE проходят в обоих клиентах, SIGTERM Gateway завершает процесс с кодом 0. Внешние модели не вызывались. Автоматический `internal/gatewayruntime` отдельно проверяет auth, идемпотентный повтор, кэш, SSE, сверку capture и неподключённые 501-маршруты; CI local-stack запускает тот же режим из собранного Docker-образа.

Для долговечного учёта используйте отдельный [режим PostgreSQL](gateway-postgres.md): резерв, проводки, usage/outbox и идемпотентный JSON-ответ сохраняются в БД. Настройки in-memory режима не пополняют PostgreSQL-кошелёк.
