# 内嵌的 models.dev 快照

`api.json.gz` 是 [models.dev](https://models.dev) 开放目录 <https://models.dev/api.json> 的 gzip 快照；数据来自 models.dev，本项目只做压缩内嵌，不做修改。

- 作用：经 `//go:embed` 编译进网关，首次运行、离线或受限网络下也能补齐模型元数据。
- 抓取时间：2026-12-05 16:04 UTC（抓取后立即压缩落盘，取的是 `api.json.gz` 首次写入的时间），同步记录在 `builtin.go` 的 `BuiltinFetchedAt`。
- 压缩方式：`gzip -9n`（不含文件名和时间戳），保证构建可复现。
- 重新生成：在 `go-gateway/` 下执行下面的命令，并同步更新 `BuiltinFetchedAt`（写 UTC 时间，可用 `date -u +%Y-%m-%dT%H:%M:%SZ` 取），
  然后运行 `go test ./internal/modelcatalog/...`。
  `curl -fsS https://models.dev/api.json | gzip -9n > internal/modelcatalog/data/api.json.gz`
