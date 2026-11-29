package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRejectsRemovedOptions(t *testing.T) {
	for _, tc := range []struct {
		name, option, want string
	}{
		{"监控关闭值", "watch_interval: 0", "watch_interval"},
		{"空监控方式", `watch_mode: ""`, "watch_mode"},
		{"上游直链", "mode: raw_url", "非法 mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := fmt.Sprintf("alist:\n  base_url: https://alist.example.com\n  token: 测试占位\ntasks:\n  - id: movie\n    source_dir: /movies\n    target_dir: %q\n    %s\n", filepath.Join(dir, "strm"), tc.option)
			file := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(file); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("旧配置应被拒绝并提示 %q，实际错误: %v", tc.want, err)
			}
		})
	}
}

func TestExampleConfigLoads(t *testing.T) {
	// Load 会调整权限，使用副本避免修改仓库里的示例文件。
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		t.Fatalf("示例配置加载失败: %v", err)
	}
	if len(cfg.Tasks) < 4 {
		t.Fatalf("示例配置应包含多数据源任务示例，实际任务数: %d", len(cfg.Tasks))
	}
}
