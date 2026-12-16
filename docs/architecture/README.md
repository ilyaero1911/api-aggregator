# Архитектура NeuroGateway — 15.10.2026

Связанные задачи: ID24_API-20–26, 31, 36. Диаграммы ниже описывают целевую архитектуру. Текущее состояние исполняемых сервисов:

| Режим | Подключённый путь | Границы |
|---|---|---|
| `foundation` по умолчанию | Health endpoints и отдельный mock-провайдер | Бизнес-маршруты Gateway возвращают 501 |
| `GATEWAY_MODE=prototype` | Аутентификация, OpenAI chat JSON/SSE, routing, кэш и учёт в памяти | Состояние сбрасывается при рестарте |
| `GATEWAY_MODE=postgres` | Тот же HTTP-путь с резервом, capture, usage/outbox и JSON replay в PostgreSQL | Один настроенный ключ и кошелёк, фиксированная стоимость, relay NATS и ClickHouse consumer в плане |

[Запуск прототипа](../gateway-prototype.md) · [Запуск с PostgreSQL](../gateway-postgres.md) · [Приёмка ID24_API-20](../zadachi/ID24_API-20.md)

## C4 L1 — контекст

```mermaid
flowchart LR
  dev[Разработчик / интегратор] -->|HTTPS SDK| ng[NeuroGateway]
  finance[Финансист организации] -->|ЛК: баланс, счета| ng
  ops[Оператор] -->|Admin + MFA| ng
  ng -->|Разрешённые запросы без платёжных данных| llm[Провайдеры LLM]
  ng -->|Платёжные ID и сумма| psp[Платёжный провайдер]
  psp -->|Подписанный webhook| ng
  ng -->|Уведомления без prompt| mail[Почта]
```

## C4 L2 — контейнеры и границы

```mermaid
flowchart TB
  subgraph RU[Контур управления — РФ, проект размещения]
    web[Next.js Web] --> api[Management API]
    admin[Admin UI — будущий модуль] --> api
    api --> pg[(PostgreSQL OLTP)]
    api --> redis[(Redis: кэш / лимиты)]
    worker[Billing / outbox worker] --> pg
    worker --> nats[(NATS JetStream)]
    nats --> analytics[Analytics consumer — план]
    analytics --> ch[(ClickHouse)]
    api --> s3[(S3: документы)]
    api --> psp[PSP]
  end
  subgraph DP[Data plane — только разрешённый регион]
    gw[Gateway] --> pg
    gw --> redis
    gw --> adapters[Provider adapters]
  end
  client[SDK] --> gw
  adapters --> allow[Allowlist: поставщик + модель + регион]
  allow --> providers[Внешние LLM]
  api --> catalog[Версионированный каталог / цены]
  catalog --> gw
```

В production это отдельные процессы/права, а не публичные прямые подключения к БД. В Compose всё локально; эта схема не доказывает регион размещения. Внешние endpoints по умолчанию выключены до юридического допуска.

## C4 L3 — компоненты Gateway

```mermaid
flowchart LR
  ingress[HTTP / SSE] --> auth[Auth + tenant context]
  auth --> policy[Validation / capability / limits]
  policy --> router[Router + price snapshot]
  router --> reserve[Wallet lock + hold transaction]
  reserve --> adapter[Provider adapter + cancellation]
  adapter --> usage[Usage normalizer]
  usage --> capture[Capture / release + immutable journal]
  capture --> outbox[Transactional outbox]
  adapter --> stream[SSE response writer]
  outbox --> relay[Relay: publish + ack]
  relay --> nats[NATS JetStream]
  nats --> analytics[Idempotent analytics consumer]
```

Новый запрос получает generation_id и tenant_id. До внешнего вызова в одной транзакции фиксируются идемпотентность, версия цены и hold. На ответе нормализуется usage; capture и outbox коммитятся вместе. При исключении/отмене выполняется release либо reconcile, если провайдер мог уже списать средства. Не повторять генерацию после первого отправленного токена. Повторная доставка события не означает повторного списания. Режим PostgreSQL реализует резерв, атомарный capture с outbox и повтор JSON после рестарта. Снимок тарифа, сверка неопределённого результата провайдера и сетевой relay относятся к целевой схеме.

## Размещение и потоки данных

| Класс | Где хранится | Выход за контур |
|---|---|---|
| Идентичности, реквизиты, кошельки | PostgreSQL в выбранном RU регионе | Только необходимые PSP поля |
| Prompt / completion | Prompt обрабатывается в памяти. Режим PostgreSQL сохраняет JSON-ответ в `generations.response_body` для идемпотентного повтора. Политика хранения и шифрования нужна до подключения пользовательских данных | Запрос отправляется выбранному endpoint. Допуск проверяется отдельно |
| Usage / цена / generation ID | PG, затем CH | Обезличенные технические метрики |
| Ключи поставщиков | Будущий secrets manager, отдельные service identities | Только заголовок выбранного адаптера, никогда в логи |
| Документы | Закрытый S3 + короткие подписанные ссылки | Авторизованный пользователь своей организации |

## Отказы и деградация

| Компонент | Поведение / восстановление |
|---|---|
| PostgreSQL | Прекратить платные вызовы до резерва; незавершённые generation сверить после восстановления |
| Redis | Финансовая истина остаётся PG; безопасный отказ ограничениям, пока нет проверенного fallback |
| NATS | PG outbox накапливается; alarm по возрасту, capture не зависит от доступности CH |
| ClickHouse | Отложенная аналитика, баланс берётся из PG; replay по event_id |
| S3 | Генерации доступны, выдача документов 503; ретраи загрузок идемпотентны |
| PSP | Новые пополнения приостановлены; имеющийся баланс доступен; webhook сохраняется до ack |
| Provider | Circuit breaker и ограниченный retry до первого токена; цена fallback явно разрешена клиентом |
| Gateway | SSE закрывается; disconnect отменяет upstream; reconcile не теряет usage |

Решения: [ADR-001](adr-001-stack.md), [ADR-002](adr-002-storage.md), [ADR-003](adr-003-cloud.md), [модель данных](data-model.md), [контракты](contracts.md), [NFR](../quality/nfr.md).

## Решение по поручению пользователя

Принято от имени Ильи по поручению заменить ожидавшуюся командную проверку асинхронным разбором; факта встречи не утверждается. [Проверка](../delivery/review-2026-10-15.md).
