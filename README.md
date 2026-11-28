# OpenDesign Flash for CLIProxyAPI

A native CLIProxyAPI plugin for OpenDesign Flash routing, workspace concurrency control, and local usage observations. Tested with CLIProxyAPI v8.0.33 on Linux amd64.

- The shared `deepseek-v4.1-flash` alias tries Eco when CLIProxyAPI selects OpenDesign. An explicit quota rejection triggers one fallback to standard Flash.
- Direct OpenDesign aliases retain their requested model and share the same concurrency limiter.
- The management page shows observed Eco requests, quota rejections, fallbacks, and concurrency events. The OpenDesign inference key supplies inference access. Official remaining allowance and reset times are unavailable.

## Install

1. Download `opendesign-flash.so` and `SHA256SUMS` from [Releases](https://github.com/c0mm4nd/opendesign-cliproxyapi/releases), then run `sha256sum -c SHA256SUMS` in the download directory.
2. Place the library in `plugins/linux/amd64/opendesign-flash.so` under your CLIProxyAPI plugin directory. For Docker, use the directory mounted into the CLIProxyAPI container.
3. Merge [config.example.yaml](config.example.yaml) into your CLIProxyAPI v8 configuration and replace both key placeholders. The two entries can use the same OpenDesign inference key. Keep existing provider groups when merging the configuration.
4. Apply the config. In CLIProxyAPI Management, open **OpenDesign 用量观测**. You can also open `/v0/resource/plugins/opendesign-flash/quota` on your management origin.

The listener runs on `127.0.0.1:18317` inside the CLIProxyAPI process. The automatic route uses `/v1` and the direct route uses `/direct/v1`.

## Workspace concurrency

With the default configuration, the same inference key shares nine concurrent slots across both OpenDesign routes. A slot stays reserved until the response completes or the client disconnects. New requests wait up to 30 seconds for a slot and receive HTTP 429 if the queue times out.

If multiple inference keys belong to one OpenDesign workspace, set `X-OpenDesign-Workspace` to the same label under each corresponding provider group's `headers`. To override the default, set `X-OpenDesign-Max-In-Flight` to the same numeric limit across those groups. Both headers are consumed locally.

OpenDesign applies its [workspace concurrency limit](https://open-design.ai/help/troubleshooting/) across API clients and its own app. The plugin controls requests routed through this CLIProxyAPI instance. It briefly retries OpenDesign's HTTP 400 `tier_limit_exceeded` on the same model before returning a persistent upstream error. Eco and standard Flash share plan credits and windows, so standard Flash can also reject a request after shared quota runs out. [OpenDesign credit rules](https://open-design.ai/help/billing/)

## Build and test

Use a Linux amd64 environment with Go and a C compiler.

```sh
go test -race ./...
go vet ./...
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o opendesign-flash.so .
```

[MIT license](LICENSE)
