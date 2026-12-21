// WeTrakr for NovaEmby：把播放、观看记录、续播点、收藏和评分与 WeTrakr 双向同步。
package main

import "github.com/Mzxya/novaemby-plugins/sdk"

func main() {
	app := &application{}
	sdk.Run(&sdk.Plugin{
		OnInit:      app.init,
		OnConfigure: app.configure,
		OnEvent:     app.event,
		Routes:      app.routes(),
		Tasks: map[string]sdk.TaskFunc{
			"Sync": app.taskSync,
		},
		OnShutdown: app.shutdown,
	})
}
