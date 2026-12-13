"""Run against gateway/testdata/toolserver; requires openai and langchain-openai."""
import json
import os

from openai import OpenAI
from langchain_openai import ChatOpenAI
from langchain_core.messages import HumanMessage, ToolMessage

base_url = os.environ["NEUROGATEWAY_TEST_URL"]
tool = {"type": "function", "function": {"name": "weather", "description": "Get weather",
        "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}
client = OpenAI(base_url=base_url, api_key="fixture-key", max_retries=0)
messages = [{"role": "user", "content": "Weather in Moscow?"}]
response = client.chat.completions.create(model="gpt-fixture", messages=messages, tools=[tool])
call = response.choices[0].message.tool_calls[0]
assert call.function.name == "weather" and json.loads(call.function.arguments) == {"city": "Moscow"}
history = messages + [response.choices[0].message.model_dump(exclude_none=True),
                     {"role": "tool", "tool_call_id": call.id, "content": "20 C"}]
assert client.chat.completions.create(model="gpt-fixture", messages=history, tools=[tool]).choices[0].message.content == "20 C"
with client.chat.completions.stream(model="gpt-fixture", messages=messages, tools=[tool]) as stream:
    streamed = stream.get_final_completion()
assert json.loads(streamed.choices[0].message.tool_calls[0].function.arguments) == {"city": "Moscow"}
print("OpenAI SDK: tool call, result round trip, streamed arguments OK")

llm = ChatOpenAI(model="gpt-fixture", base_url=base_url, api_key="fixture-key", max_retries=0, use_responses_api=False).bind_tools([tool])
first = llm.invoke([HumanMessage(content="Weather in Moscow?")])
assert first.tool_calls[0]["args"] == {"city": "Moscow"}
final = llm.invoke([HumanMessage(content="Weather in Moscow?"), first,
                    ToolMessage(content="20 C", tool_call_id=first.tool_calls[0]["id"])])
assert final.content == "20 C"
chunks = list(llm.stream([HumanMessage(content="Weather in Moscow?")]))
assembled = chunks[0]
for chunk in chunks[1:]:
    assembled += chunk
assert assembled.tool_calls[0]["args"] == {"city": "Moscow"}
print("LangChain: tool call, result round trip, streamed arguments OK")
