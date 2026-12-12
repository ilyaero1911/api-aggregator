// npm install ai @ai-sdk/openai in this directory, or set SDK_PACKAGES to an
// external package.json so dependencies can remain outside the repository.
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
const require = createRequire(process.env.SDK_PACKAGES || import.meta.url);
const { generateText, streamText, tool, jsonSchema, stepCountIs } = await import(pathToFileURL(require.resolve("ai")).href);
const { createOpenAI } = await import(pathToFileURL(require.resolve("@ai-sdk/openai")).href);
const openai = createOpenAI({ baseURL: process.env.NEUROGATEWAY_TEST_URL, apiKey: "fixture-key" });
let executions = 0;
const settings = {
  model: openai.chat("gpt-fixture"),
  tools: { weather: tool({
    description: "Get weather",
    inputSchema: jsonSchema({ type: "object", properties: { city: { type: "string" } }, required: ["city"] }),
    execute: async ({ city }) => { assert.equal(city, "Moscow"); executions++; return "20 C"; },
  }) },
  stopWhen: stepCountIs(2),
  prompt: "Weather in Moscow?",
};
const result = await generateText(settings);
assert.equal(result.text, "20 C");
assert.equal(executions, 1);
const streamed = streamText(settings);
assert.equal(await streamed.text, "20 C");
assert.equal(executions, 2);
console.log("Vercel AI SDK: generateText and streamText tool loops OK");
