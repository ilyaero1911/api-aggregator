# Gateway: атомарный capture, usage и outbox

`GATEWAY_MODE=postgres` подключает HTTP Gateway к существующей PostgreSQL-модели. Это конфигурация одного клиентского ключа и кошелька с фиксированной стоимостью вызова; production-расчёт по тарифам, многопользовательский control plane и Anthropic ingress сюда не входят.

Перед запуском применяются все миграции, включая `00004_gateway_settlement.sql`. Новый режим не создаёт и не пополняет кошельки при старте. Клиентский ключ сверяется с hash и владельцем кошелька в БД; при каждом резервировании проверяется его актуальное состояние.

Для локального Compose-стенда с `deploy/seed.sql`:

```sh
GATEWAY_MODE=postgres \
GATEWAY_API_KEY=ng_local_demo_only \
GATEWAY_DATABASE_URL=postgres://ngdev:local_dev_only@127.0.0.1:5432/neurogateway?sslmode=disable \
GATEWAY_TENANT_ID=00000000-0000-0000-0000-000000000001 \
GATEWAY_API_KEY_ID=00000000-0000-0000-0000-000000000201 \
GATEWAY_WALLET_ID=00000000-0000-0000-0000-000000000301 \
GATEWAY_AVAILABLE_ACCOUNT_ID=00000000-0000-0000-0000-000000000402 \
GATEWAY_REVENUE_ACCOUNT_ID=00000000-0000-0000-0000-000000000403 \
go run ./services/gateway
```

Все значения выше — публичные synthetic credentials локального стенда. URL upstream по умолчанию остаётся `http://127.0.0.1:8089/v1`; модель — `mock/chat`. Внутри Docker-сети адрес mock — `http://mock-provider:8080/v1`. Остальные HTTP-настройки описаны в [локальном runtime](gateway-prototype.md).

PostgreSQL хранит деньги в **микрокопейках: 100000000 = 1 рубль**. GATEWAY_HOLD_MICROKOPECKS задаёт фиксированный резерв/capture, по умолчанию 10000; cache hit стоит 1 микрокопейку. Эти единицы отличаются от in-memory Ledger. GATEWAY_INITIAL_BALANCE не пополняет БД. Изменение стоимости требует новой конфигурации, не подменяет прайсинг по usage.

Резервирование блокирует строку кошелька, проверяет доступный баланс за вычетом активных holds и фиксирует request hash и lease. Истёкшие holds восстанавливаются при следующем резервировании. Старый lease не может освободить или списать резерв, уже переданный другому запросу. Idempotency-Key разделён по tenant, кошельку и ключу клиента; другое тело отклоняется.

Одна транзакция фиксирует balanced capture journal, usage_events, pending outbox, результат JSON и состояние generation/hold. При ошибке любой части откатывается всё. JSON отправляется после COMMIT, финальный SSE `[DONE]` — после COMMIT. При сбое учёта поток может содержать уже отправленные токены, но не маркер успеха. Исчезновение БД не переключает шлюз на in-memory баланс, `/readyz` возвращает 503.

После перезапуска тот же Idempotency-Key воспроизводит сохранённый JSON без upstream и нового списания. Завершённый SSE повторно не воспроизводится и не списывается. JSON-результат включает текст ответа и сохраняется в `generations.response_body`; prompt не сохраняется. Production retention/шифрование таких ответов требуется определить перед подключением пользовательских данных.

Outbox использует событие `usage.captured.v1` с явным `amount_microkopecks`, без prompt/response. [Схема события](../schema/settlement-event.schema.json). `pgledger.PublishOne` помечает запись опубликованной после acknowledgement; при сбое повторяет тот же event_id. `pgledger.Accept` сохраняет receipt и проекцию потребителя одной транзакцией: дубликат не применяется снова, подмена payload при том же ID отклоняется. Это at-least-once доставка с дедупликацией; сетевой relay к NATS/аналитике остаётся отдельной интеграцией.

`make test-db` запускает SQL-тесты через официальный PostgreSQL-драйвер и PGlite Socket: rollback при ошибке outbox, lease recovery, replay после аварийного завершения отдельного процесса, повтор доставки, атомарность consumer receipt/проекции и HTTP JSON/SSE. Конкурентные DB-транзакции проверяются отдельно на настоящем PostgreSQL; PGlite не выдаётся за доказательство конкурентности production PostgreSQL.
