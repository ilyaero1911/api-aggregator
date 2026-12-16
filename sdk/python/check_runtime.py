"""Optional smoke check against a running local prototype with official OpenAI SDK."""
import os

from openai import OpenAI

with OpenAI(
    base_url=os.environ.get("GATEWAY_TEST_BASE", "http://127.0.0.1:8080/v1"),
    api_key=os.environ.get("GATEWAY_TEST_KEY", "local-client-key"),
    max_retries=0,
) as client:
    request = {
        "model": "mock/chat",
        "messages": [{"role": "user", "content": "synthetic Python runtime check"}],
    }
    reply = client.chat.completions.create(**request)
    assert reply.choices[0].message.content == "mock response"
    assert reply.usage.total_tokens == 2
    content = ""
    with client.chat.completions.create(**request, stream=True) as stream:
        for chunk in stream:
            if chunk.choices:
                content += chunk.choices[0].delta.content or ""
    assert content == "mock response"
print("OpenAI Python runtime JSON/SSE: PASS")
