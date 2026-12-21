package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

func jsonMarshal(v any) ([]byte, error)   { return json.Marshal(v) }
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// readPageAsset 读取插件包里的 assets/page.html（插件进程从 bin/ 下运行）。
func readPageAsset() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	for _, p := range []string{
		filepath.Join(dir, "..", "assets", "page.html"),
		filepath.Join(dir, "assets", "page.html"),
	} {
		if b, err := os.ReadFile(p); err == nil {
			return string(b), nil
		}
	}
	return "", os.ErrNotExist
}

// fallbackPage 只在插件包缺少 assets/page.html 时兜底显示。
const fallbackPage = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>WeTrakr</title></head>
<body style="font:15px/1.6 system-ui,sans-serif;padding:24px">
<h1>WeTrakr</h1>
<p>插件页面资源 <code>assets/page.html</code> 缺失，请重新安装插件。</p>
<p>你仍然可以在 NovaEmby 的「插件 → WeTrakr → 插件设置」里配置 API Key；账户链接需要在页面中完成。</p>
</body></html>`
