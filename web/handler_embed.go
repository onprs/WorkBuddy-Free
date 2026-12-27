//go:build webui

package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var files embed.FS

// Handler 只提供已嵌入的静态文件。SPA 的 hash 路由不会发到服务端。
func Handler() http.Handler {
	static, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	server := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		p := r.URL.Path
		if p == "/" || p == "/index.html" {
			w.Header().Set("Cache-Control", "no-cache")
			server.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(p, "/assets/") || p != path.Clean(p) {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(static, strings.TrimPrefix(p, "/"))
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		server.ServeHTTP(w, r)
	})
}
