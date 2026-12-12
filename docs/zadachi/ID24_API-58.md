# ID24_API-58 · E04-12: tool/function calling

13.12.2026. Реализация для `main`, ветка `codex/ilya-tool-calling`. Илья указан соисполнителем в исходном описании задачи Sfera; основной исполнитель сохранён.

Шлюз теперь передаёт определения функций, режим выбора, настройки параллельности и полную историю в адаптер. Принимает сообщения assistant с `tool_calls` и результаты `role: tool`. Некорректные ссылки, повторные ID, незавершённые вызовы и неизвестная выбранная функция дают 400. При отсутствии подходящего эндпоинта с `Tools: true` запрос также получает 400, без вызова провайдера и списания.

Функции исполняет клиентское приложение. Шлюз переводит форматы и возвращает аргументы. Ответ с неизвестной функцией, нарушенным обязательным выбором или некорректным JSON отклоняется. Для tools отключён кэш текстовых ответов: разные определения функций и результаты не могут получить ответ из общего текстового кэша.

## Форматы

| Протокол | Определения | История вызова и результата | Выбор |
|---|---|---|---|
| OpenAI / DeepSeek | `tools[].function` | `tool_calls` / `role: tool`, `tool_call_id` | `auto`, `none`, `required`, именованная функция |
| Anthropic | `tools[].input_schema` | `tool_use` / `tool_result`, исходный ID | `auto`, `none`, `any`, `tool` |
| Gemini generateContent | `functionDeclarations`, `parametersJsonSchema` | `functionCall` / `functionResponse`, ID и имя | `AUTO`, `NONE`, `ANY` + `allowedFunctionNames` |
| GigaChat | `functions` | `function_call` / `role: function` | `auto`, `none`, имя функции |

Anthropic `parallel_tool_calls: false` преобразуется в `disable_parallel_tool_use: true`. Gemini не гарантирует этот режим: адаптер возвращает 400. GigaChat принимает один вызов на сообщение; `required` поддерживается с одной функцией, иначе 400. Неподдерживаемые гарантии не заменяются режимом `auto`. `strict: true` передаётся нативно OpenAI/DeepSeek, для остальных адаптеров этого среза возвращается 400; поддержка structured outputs остаётся задачей ID24_API-59.

SSE-парсер собирает фрагменты аргументов с устойчивыми индексами, включая перемежающиеся вызовы. Индекс блока Anthropic переводится в индекс функции: текстовый блок не смещает индексы tool calls. Пустые аргументы Anthropic становятся `{}`. ID, имя и аргументы сохраняются в следующем ходе. Gemini `thoughtSignature` возвращается в расширении `tool_calls[].extra_content.google.thought_signature`; приложение должно сохранить его при передаче истории. Режим Gemini `streamFunctionCallArguments` не включён: используются полные объекты `functionCall` из стандартного SSE.

Обрыв SSE не считается успешным завершением. До первого отправленного chunk возможен fallback, после него повтор на другом эндпоинте запрещён. Успешная генерация списывается один раз; два хода диалога — две генерации. Биллинг сохраняет текущую модель резервирования учебного проекта.

## Подключение

`adapters.ChatHTTP` реализует HTTP-запрос и SSE для перечисленных протоколов. `BaseURL` — доверенная конфигурация сервиса с версией API: например, OpenAI `/v1`, Anthropic `/v1`, Gemini `/v1beta`. Ключи задаются конфигурацией процесса. Они не берутся из клиентского тела и не добавляются в URL. Перенаправления HTTP не выполняются.

```go
clients := map[string]adapters.ChatHTTP{
    "openai": {Provider: "openai", BaseURL: "https://api.openai.com/v1", APIKey: os.Getenv("OPENAI_API_KEY")},
}
service.Chat = func(ctx context.Context, endpoint routing.Endpoint, request adapters.ChatRequest, emit func(adapters.ChatDelta) error) (adapters.Reply, error) {
    client, ok := clients[endpoint.Provider]
    if !ok {
        return adapters.Reply{}, apierr.New(apierr.NoAvailableProvider, "адаптер не настроен")
    }
    return client.Call(ctx, request, emit)
}
```

Для каждого провайдера в runtime-каталоге нужен верный model ID и признак `Tools: true`. Транспорт подключается явно; production-конфигурацию, реальные ключи и инфраструктуру это изменение не создаёт. Срез переводит текст и tool blocks; мультимодальность остаётся задачей ID24_API-61. Ограничения конкретной модели, например доступность принудительного вызова, определяются её API.

## Проверки

```sh
go test ./...
go test -race ./adapters -run 'TestTool|TestAnthropicStream|TestGeminiSignature'
go test -race ./gateway ./routing
go vet ./...
python3 -m unittest discover -v
python3 tools/check_risks.py
node --test sdk/ts/client.test.mjs
```

`TestToolConversationAcrossProviders` выполняет полный HTTP-диалог через OpenAI, Anthropic, Gemini и GigaChat в обычном и потоковом режимах: функция → результат → финальный текст. Проверяются JSON каждого протокола и две сбалансированные проводки. Отдельно проверяются режимы выбора, неверная история, порядок перемежающихся дельт, подпись Gemini и обрыв стрима.

Общий запуск `go test -race ./...` обнаружил ограничение существующего `TestCatalogAudioCountAndCite`: подсчёт 100 тысяч слов с инструментированием занял около 60 мс при пороге 50 мс. Порог не изменён. Обычный набор и указанные выше отдельные проверки race выполняются раздельно. Python CI-проверки проходят; покрытие billing/pricing/fx — 96%. OpenAPI проверен валидатором 3.1, `go vet` проходит.

Проверены настоящие клиенты: OpenAI Python **3.68.0**, LangChain OpenAI **1.8.9** (core **1.9.4**), Vercel AI SDK **7.1.5** с OpenAI provider **4.0.134**. OpenAI и LangChain проходят обычный диалог и сборку аргументов в стриме; Vercel проходит `generateText` и `streamText` с исполнением функции и вторым ходом. Сервер и upstream в этих проверках локальные, ответы детерминированы. Платные API и production не вызывались; качество и доступность реальных моделей эти проверки не подтверждают.

Повтор проверки SDK:

```sh
go run ./gateway/testdata/toolserver
# Сервер выводит http://127.0.0.1:<port>/v1. В другом терминале:
export NEUROGATEWAY_TEST_URL=http://127.0.0.1:<port>/v1
python3 -m venv /tmp/neurogateway-tools-venv
/tmp/neurogateway-tools-venv/bin/pip install openai==3.68.0 langchain-openai==1.8.9
/tmp/neurogateway-tools-venv/bin/python sdk/python/check_tools.py
npm install --prefix /tmp/neurogateway-tools-js ai@7.1.5 @ai-sdk/openai@4.0.134 zod@4.6.7
SDK_PACKAGES=/tmp/neurogateway-tools-js/package.json node sdk/ts/check-tools.mjs
```

## Источники протоколов

- [OpenAI function calling](https://developers.openai.com/api/docs/guides/function-calling).
- [Anthropic parallel tool use](https://platform.claude.com/docs/en/agents-and-tools/tool-use/parallel-tool-use), [streaming](https://platform.claude.com/docs/en/build-with-claude/streaming).
- [Gemini function calling](https://ai.google.dev/gemini-api/docs/function-calling).
- [Режимы функций GigaChat](https://developers.sber.ru/docs/ru/gigachat/guides/functions/function-calling-modes).
