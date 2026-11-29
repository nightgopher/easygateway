package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"time"

	"github.com/nightgopher/easygateway/internal/provider"
)

// configWatchInterval 是 providers.yaml 的内容检查周期。文件很小，轮询成本
// 可忽略；取 2 秒让「编辑保存 → 网关生效」在体感上接近即时，又不至于在编辑器
// 多次落盘的窗口里连环触发。
const configWatchInterval = 2 * time.Second

// watchConfigFile 轮询 providers.yaml：内容变化时自动热重载，编辑保存即生效，
// 不再需要记得 SIGHUP 或管理端点（两者保留为手动触发方式）。加载失败只记录
// 错误并保留上一份可用配置（ConfigReloader 的既有语义），文件修好后下一轮
// 检测到新内容会自动再试。
//
// 基线摘要同步建立：避免「启动后第一个检查周期内的编辑」被当成基线而吞掉。
// 初始读取失败（文件尚不存在）时以空摘要起步，文件一旦出现即自动装载。
func watchConfigFile(ctx context.Context, reloader *provider.ConfigReloader, path string, interval time.Duration, logger *log.Logger) {
	lastSum, err := fileDigest(path)
	if err != nil {
		logger.Printf("Config watch: initial read of %s: %v (will load on first change)", path, err)
		lastSum = ""
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
			sum, err := fileDigest(path)
			if err != nil {
				// 编辑器原子替换的瞬间可能短暂读不到；跳过本轮，下轮重读。
				continue
			}
			if sum == lastSum {
				continue
			}
			lastSum = sum
			if _, err := reloader.Reload(); err != nil {
				logger.Printf("providers.yaml changed; reload failed, keeping previous configuration: %v", err)
			} else {
				logger.Print("providers.yaml changed; configuration reloaded")
			}
		}
	}()
}

// fileDigest 返回文件内容的 SHA-256 摘要，用内容而非 mtime 判断变化：touch、
// 权限变更这类无内容变化的事件不触发重载。
func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
