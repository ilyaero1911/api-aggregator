// Set SDK_PACKAGES to an external package.json to keep optional dependencies
// outside the repository, as in check-tools.mjs.
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
const require = createRequire(process.env.SDK_PACKAGES || import.meta.url);
const { default: OpenAI } = await import(pathToFileURL(require.resolve("openai")).href);

const client = new OpenAI({
  baseURL: process.env.GATEWAY_TEST_BASE ?? "http://127.0.0.1:8080/v1",
  apiKey: process.env.GATEWAY_TEST_KEY ?? "local-client-key",
  maxRetries: 0,
});
const request = {
  model: "mock/chat",
  messages: [{ role: "user", content: "synthetic JavaScript runtime check" }],
};
const reply = await client.chat.completions.create(request);
if (
  reply.choices[0].message.content !== "mock response" ||
  reply.usage.total_tokens !== 2
) {
  throw new Error("OpenAI JavaScript runtime JSON mismatch");
}
let content = "";
for await (const chunk of await client.chat.completions.create({
  ...request,
  stream: true,
})) {
  content += chunk.choices[0]?.delta?.content ?? "";
}
if (content !== "mock response")
  throw new Error("OpenAI JavaScript runtime SSE mismatch");
console.log("OpenAI JavaScript runtime JSON/SSE: PASS");
