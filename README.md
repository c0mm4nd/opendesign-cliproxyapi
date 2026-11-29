# OpenDesign CLIProxyAPI Plugin

Use OpenDesign with CLIProxyAPI. The plugin adds Eco-first routing for DeepSeek V4.1 Flash, a shared concurrency limit for OpenDesign requests, and a usage page in the Management Center.

## Requirements

- CLIProxyAPI v8 on Linux amd64, tested with v8.0.33
- An OpenDesign inference API key

## Installation

Download `opendesign-flash.so` and `SHA256SUMS` from [GitHub Releases](https://github.com/c0mm4nd/opendesign-cliproxyapi/releases). Verify the download, then copy the library to the `linux/amd64` subdirectory of your CLIProxyAPI plugin directory.

```sh
sha256sum -c SHA256SUMS
install -D -m 0644 opendesign-flash.so /path/to/plugins/linux/amd64/opendesign-flash.so
```

For Docker, use the host directory mounted as CLIProxyAPI's plugin directory.

## Configuration

Merge [config.example.yaml](config.example.yaml) into your existing `config.yaml`. Enable `opendesign-flash` under `plugins.configs` and add the two OpenDesign entries under `api-keys.openai-compatibility`. Use your OpenDesign inference key in both entries.

```yaml
plugins:
  enabled: true
  configs:
    opendesign-flash:
      enabled: true
```

Keep the loopback URLs from the example and preserve your existing provider entries. Save the configuration to load the plugin and register the model aliases.

## Usage

Use your existing CLIProxyAPI endpoint and client key. The OpenDesign key is used only in the server configuration.

| Model ID | Behavior |
| --- | --- |
| `deepseek-v4.1-flash` | When CLIProxyAPI picks OpenDesign for this alias, try Eco first. Retry once with standard Flash if Eco rejects the request for quota or context length. |
| `opendesign/deepseek-v4.1-flash` | Request standard Flash from OpenDesign. |
| `opendesign/deepseek-v4.1-flash-eco` | Request Flash Eco from OpenDesign. |
| `opendesign/deepseek-v4-pro` | Request V4 Pro from OpenDesign. |

```sh
curl -fsS http://127.0.0.1:8317/v1/chat/completions \
  -H "Authorization: Bearer $CLIPROXY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"opendesign/deepseek-v4.1-flash","messages":[{"role":"user","content":"Hello"}]}'
```

## Concurrency

The automatic route and explicit models share **9 concurrent slots per OpenDesign key** by default. Streamed responses hold a slot until they finish or the client disconnects. Requests can wait up to 30 seconds for a slot before receiving HTTP 429.

Set these optional headers on the relevant OpenDesign provider entries under `api-keys.openai-compatibility`. Use the same settings on every entry that belongs to the same workspace.

| Header | Default | Description |
| --- | --- | --- |
| `X-OpenDesign-Max-In-Flight` | `9` | Override the concurrency limit with a value from 1 to 50. |
| `X-OpenDesign-Workspace` | Group by inference key | Set the same label on entries that use different keys for one workspace. |

If OpenDesign returns `tier_limit_exceeded`, the plugin briefly retries the same model. OpenDesign counts requests from its app and other API clients toward the same workspace limit. [OpenDesign concurrency limits](https://open-design.ai/help/troubleshooting/)

## Usage page

Open **OpenDesign 用量观测** in the CLIProxyAPI Management Center. The page shows Eco requests, quota and context rejections, Flash fallbacks, and concurrency events observed by this instance. Counters start when the plugin loads. Official remaining quota and reset times are unavailable with an inference key.

## Build from source

Use Go 1.24.1 or later and a C compiler on the target Linux host.

```sh
go test -race ./...
go vet ./...
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o opendesign-flash.so .
```

## License

[MIT](LICENSE)
