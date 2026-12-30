// Ceo Downloader: a small background program that keeps downloading whether or not any window is open.
package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed web/index.html
var page string

//go:embed web/logo.png
var logo []byte

//go:embed web/fonts/*.woff2
var fonts embed.FS

func lockThread() { runtime.LockOSThread() }

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func openWindow(u string) {
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		edge := filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`)
		if _, err := os.Stat(edge); err == nil {
			exec.Command(edge, "--app="+u, "--window-size=900,680").Start()
			return
		}
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
}

func main() {
	background := len(os.Args) > 1 && os.Args[1] == "--background"
	addr := "127.0.0.1:" + env("CEO_PORT", "6877")
	self := "http://" + addr
	l, err := net.Listen("tcp", addr)
	if err != nil { // already running: just show it
		if !background {
			openWindow(self)
		}
		return
	}
	data := env("CEO_DATA", filepath.Join(os.Getenv("LOCALAPPDATA"), "CeoDownloader"))
	os.MkdirAll(data, 0700)
	tokenFile := filepath.Join(data, "token")
	b, _ := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(b))
	if len(token) < 32 {
		token = randHex(24)
		if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
			return
		}
	}

	e := NewEngine(data)
	if err := e.startAria(); err != nil {
		os.WriteFile(filepath.Join(data, "error.log"), []byte(err.Error()), 0600)
		return
	}
	go e.Run()

	reply := func(w http.ResponseWriter, v any, err error) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(400)
			v = map[string]string{"error": err.Error()}
		}
		json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Write([]byte(strings.Replace(page, "__TOKEN__", token, 1)))
	})
	mux.HandleFunc("GET /logo.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(logo)
	})
	files := http.FileServerFS(fonts)
	mux.HandleFunc("GET /fonts/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=31536000")
		r.URL.Path = "/web" + r.URL.Path
		files.ServeHTTP(w, r)
	})
	// An open window reloads itself when a newer version has taken over.
	sum := sha256.Sum256([]byte(page))
	ui := hex.EncodeToString(sum[:6])
	api := func(path string, h func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Ceo-Token") != token {
				http.Error(w, "no", 403)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			h(w, r)
		})
	}
	api("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		list := []Job{}
		for _, j := range e.Jobs {
			c := *j
			c.Headers = nil // cookies stay here
			list = append(list, c)
		}
		reply(w, map[string]any{"jobs": list, "settings": e.Set, "meter": &e.meter, "lifetime": e.Life, "ui": ui}, nil)
	})
	api("POST /api/add", func(w http.ResponseWriter, r *http.Request) {
		var a AddReq
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			reply(w, nil, err)
			return
		}
		j, err := e.Add(a)
		if err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, map[string]string{"id": j.ID}, nil)
	})
	api("POST /api/act", func(w http.ResponseWriter, r *http.Request) {
		var a struct{ ID, Action, Value string }
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, true, e.Act(a.ID, a.Action, a.Value))
	})
	api("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var s Settings
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			reply(w, nil, err)
			return
		}
		e.Configure(s)
		reply(w, true, nil)
	})
	api("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		reply(w, e.Hist, nil)
	})
	api("GET /api/storage", func(w http.ResponseWriter, r *http.Request) { reply(w, e.Storage(), nil) })
	api("POST /api/recycle", func(w http.ResponseWriter, r *http.Request) {
		var a struct{ Path string }
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, true, e.Recycle(a.Path))
	})
	api("POST /api/bulk", func(w http.ResponseWriter, r *http.Request) {
		var a struct{ Action string }
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			reply(w, nil, err)
			return
		}
		e.Bulk(a.Action)
		reply(w, true, nil)
	})
	api("POST /api/pick", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]string{"dir": pickFolder()}, nil) })
	api("POST /api/autostart", func(w http.ResponseWriter, r *http.Request) {
		var a struct{ On *bool }
		json.NewDecoder(r.Body).Decode(&a)
		if a.On != nil && os.Getenv("CEO_PORT") == "" { // a test copy leaves the real setting alone
			setAutostart(*a.On)
		}
		reply(w, map[string]bool{"on": autostart()}, nil)
	})
	api("POST /api/abort", func(w http.ResponseWriter, r *http.Request) {
		hidden("shutdown.exe", "/a").Run()
		reply(w, true, nil)
	})
	api("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		reply(w, true, nil)
		go e.Shutdown()
	})

	if !background {
		openWindow(self)
	}
	http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr { // a web page that points its own name at 127.0.0.1 gets nothing
			http.Error(w, "no", 403)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}
