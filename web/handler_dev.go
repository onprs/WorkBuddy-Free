//go:build !webui

package webui

import "net/http"

// Handler 返回 404；开发时可独立运行 Vite。
func Handler() http.Handler { return http.NotFoundHandler() }
