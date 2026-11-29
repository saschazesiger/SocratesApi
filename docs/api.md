# 🔌 API

The model API is OpenAI- and Anthropic-compatible and lives on the same port as the interface, under `/v1`.

| | |
|---|---|
| **Base URL** | `http://<host>:8080/v1` (Anthropic clients: `http://<host>:8080`) |
| **Key** | `Authorization: Bearer sk-soc-…`, or `x-api-key: sk-soc-…` |
| **Model** | any name: requests go to the active model. In [auto mode](#-auto-mode) the name chooses the model. `GET /v1/models` names them. |

Clients may call it by any host name (no host-name check on `/v1` and `/health`); keys protect it.

## 🌐 Through the Cloudflare tunnel

With the tunnel of *Settings* → *Remote access*, the model API is reachable from anywhere:

| | |
|---|---|
| **Base URL** | `https://socrates.example.com/v1` (the tunnel's address; the *API* page shows it when opened through the tunnel) |
| **Login** | none: Cloudflare Access lets `/v1` through (an Access application of its own, *Bypass*), API clients cannot sign in there |
| **Key** | always required through the tunnel, even with *Require an API key* off |
| **Everything else** | the interface, `/api` and `/health` need the Access login |

A tunnel set up before this version needs *Repair* once (*Settings* → *Remote access*) to create the Access
application for `/v1`; until then the tunnel's check says the model API asks for a login.

## 🔑 API keys

*API* → **Create a key**, give it the name of the app (`opencode`, `laptop`). The key is shown **once**; Socrates
keeps only its SHA-256. Each key shows when it was last used, its requests and tokens; **Revoke** ends it at once.

Keys are required by default. *API* → *Settings* → **Require an API key** off makes the API open to everybody who
can reach the port; keys still work and are still counted.

## 📜 Endpoints

| Method | Path | Notes |
|---|---|---|
| POST | `/v1/chat/completions` | streaming, `tools` / `tool_choice`, `response_format` (JSON schema), images (`image_url`) with a vision model, reasoning in `reasoning_content`, `chat_template_kwargs` (e.g. `{"enable_thinking": false}`) |
| POST | `/v1/completions` | plain text completion |
| GET | `/v1/models` | the active model |
| POST | `/v1/embeddings` | needs an embedding model |
| POST | `/v1/messages` | Anthropic Messages: streaming, tools, `thinking` blocks |
| POST | `/v1/messages/count_tokens` | Anthropic token count |
| POST | `/v1/audio/transcriptions` | needs a speech model: multipart `file` (wav, mp3, flac, ogg, m4a, webm, opus), `model`, `language` (else the model's setting), `response_format` (`json`, `text`, `verbose_json`, `srt`, `vtt`); long recordings are split and joined |
| GET | `/health` | no key needed: `200 {"status":"ready"}` or `503` |

Everything else under `/v1/` is passed to llama-server as it is (for example `/v1/responses` where llama.cpp has it).

A speech model answers only `/v1/audio/transcriptions`; other endpoints say so (`400`) unless auto mode loads a
language model for them.

**While the model loads** a request waits (up to 20 minutes, `SOCRATES_LOAD_TIMEOUT`) and then runs. With no
active model it fails at once with `503` and a message that says so.

**Errors** come in the OpenAI shape: `{"error": {"message": "…", "type": "…", "code": 401}}`.

## 🔁 Auto mode

*Settings* → **Auto mode**. Off by default: every request goes to the active model.

| With auto mode on | |
|---|---|
| Choosing | `model` names the model: its id (`GET /v1/models`), its name or its Hugging Face repository (`Flurin17/cohere-transcribe-swiss-german`) |
| Other names | `gpt-4o`, `whisper-1`, `local` … get the active model if it suits the endpoint, else the model of the right kind used last (`/v1/audio/transcriptions` → a speech model) |
| Switching | one model in memory at a time; a request for another model waits until the running requests are done, then that model is loaded (requests that come meanwhile wait behind it) |
| Unloading | after **Unload after** minutes without requests (15 by default; 0 = never); the next request loads it again |
| `GET /v1/models` | every installed model, with `"kind": "transcription"` for speech models |

Measured on an RTX 3090: switching to Qwen3-0.6B ~2 s, to Cohere Transcribe (4.1 GB) ~5 s, to Huihui Qwen3.8 27B
(17 GB) ~26 s including the answer.

## 🎙️ Transcription

```sh
curl http://<host>:8080/v1/audio/transcriptions -H "Authorization: Bearer $SOCRATES_API_KEY" \
  -F file=@aufnahme.m4a -F model=cohere-transcribe-swiss-german-f16 -F language=de
# {"text": "Die Lokomotiven hatten eine Handbremse."}
```

```python
text = client.audio.transcriptions.create(model="cohere-transcribe-swiss-german-f16",
                                          file=open("aufnahme.wav", "rb"), language="de").text
```

## 🧩 opencode

`opencode.json` in your project (or `~/.config/opencode/opencode.json`); the API page has it with your address and
model filled in:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "socrates": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Socrates API",
      "options": { "baseURL": "http://<host>:8080/v1", "apiKey": "{env:SOCRATES_API_KEY}" },
      "models": {
        "huihui-qwen3.8-27b-abliterated-ud-q4_k_xl": {
          "name": "Huihui Qwen3.8 27B",
          "limit": { "context": 130560, "output": 32768 },
          "attachment": true,
          "modalities": { "input": ["text", "image"], "output": ["text"] }
        }
      }
    }
  },
  "model": "socrates/huihui-qwen3.8-27b-abliterated-ud-q4_k_xl"
}
```

```sh
export SOCRATES_API_KEY=sk-soc-...
opencode
```

`limit.context` lets opencode compact the conversation before it outgrows the model's context. `attachment` and
`modalities` are only for models with a vision projector: without them opencode treats the model as text-only and
answers images with "this model does not support image input"; the API page adds them when the projector is loaded. In scripts, close
stdin for `opencode run` (`opencode run "…" < /dev/null`), otherwise it waits for input before sending anything. Tested: opencode
1.19 writes and runs files with tool calls against Qwen3.8 27B.

## 🐍 OpenAI Python SDK

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://<host>:8080/v1", api_key=os.environ["SOCRATES_API_KEY"])
stream = client.chat.completions.create(
    model="local",
    messages=[{"role": "user", "content": "Hello!"}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="", flush=True)
```

## 🅰️ Anthropic clients

```sh
export ANTHROPIC_BASE_URL="http://<host>:8080"
export ANTHROPIC_AUTH_TOKEN="$SOCRATES_API_KEY"
export ANTHROPIC_MODEL="local"
```

## 🌐 curl

```sh
curl http://<host>:8080/v1/chat/completions \
  -H "Authorization: Bearer $SOCRATES_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"local","messages":[{"role":"user","content":"What is the weather in Bern?"}],
       "tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object",
       "properties":{"city":{"type":"string"}},"required":["city"]}}}]}'
```

## 📈 Request log

*API* → **Recent requests**: time, key, endpoint, prompt / cached / generated tokens, tok/s, duration and status of
the last 100 requests (the database keeps 2 000). Requests in flight show on the Models page and in the chat's
status line, with the progress of the prompt.
