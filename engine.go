package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job is one download. jobs.json is the truth; aria2 only does the moving.
type Job struct {
	ID      string    `json:"id"`
	URL     string    `json:"url"`
	Dir     string    `json:"dir"`
	Name    string    `json:"name"`
	Headers []string  `json:"headers,omitempty"`
	State   string    `json:"state"` // queued active paused done error expired
	Done    int64     `json:"done"`
	Total   int64     `json:"total"`
	Speed   int64     `json:"speed"`
	Conns   int       `json:"conns"`
	Note    string    `json:"note"`
	SHA256  string    `json:"sha256,omitempty"`
	Added   time.Time `json:"added"`

	Limit    int       `json:"limit,omitempty"` // KB/s for this one
	Elapsed  int64     `json:"elapsed"`         // seconds spent downloading
	Peak     int64     `json:"peak"`
	Finished time.Time `json:"finished,omitempty"`
	Pieces   string    `json:"pieces,omitempty"` // 0-9 per cell of the map

	gid   string
	next  time.Time
	tries int
}

type Settings struct {
	Dir   string `json:"dir"`
	Max   int    `json:"max"`
	Limit int    `json:"limit"` // KB/s, 0 = none
	// Zero values are the defaults, so an older jobs.json reads fine.
	Conns    int    `json:"conns"`
	MinSplit int    `json:"minSplit"` // MB
	Retry    int    `json:"retry"`    // seconds
	Agent    string `json:"agent"`
	Proxy    string `json:"proxy"`
	Sort     bool   `json:"sort"` // folders by kind
	Quiet    bool   `json:"quiet"`
	Sleepy   bool   `json:"sleepy"` // let the laptop sleep while downloading
	Schedule bool   `json:"schedule"`
	From     string `json:"from"` // HH:MM
	To       string `json:"to"`
	After    string `json:"after"` // "", "sleep", "shutdown": once, when all is done
	Theme    string `json:"theme"`
	Calm     bool   `json:"calm"` // no animations
}

type Record struct {
	Name     string    `json:"name"`
	Dir      string    `json:"dir"`
	URL      string    `json:"url"`
	Size     int64     `json:"size"`
	Seconds  int64     `json:"seconds"`
	Peak     int64     `json:"peak"`
	Finished time.Time `json:"finished"`
}

func (s *Settings) defaults() {
	s.Max = min(10, max(1, s.Max))
	if s.Conns < 1 || s.Conns > 16 {
		s.Conns = 16
	}
	if s.MinSplit < 1 {
		s.MinSplit = 4
	}
	s.MinSplit = min(1024, s.MinSplit)
	if s.Retry < 1 {
		s.Retry = 3
	}
	s.Limit = max(0, s.Limit)
	if s.From == "" {
		s.From, s.To = "00:00", "06:00"
	}
}

// open reports whether downloads may run at this time of day.
func (s Settings) open(now time.Time) bool {
	if !s.Schedule || s.From == s.To {
		return true
	}
	t := now.Format("15:04")
	if s.From < s.To {
		return t >= s.From && t < s.To
	}
	return t >= s.From || t < s.To
}

type Engine struct {
	mu     sync.Mutex
	data   string
	Jobs   []*Job   `json:"jobs"`
	Set    Settings `json:"settings"`
	Hist   []Record `json:"history"`
	Life   int64    `json:"lifetime"` // bytes ever downloaded
	meter  Meter
	rpc    string
	secret string
	aria   *exec.Cmd
	dead   chan struct{}
	awake  chan bool
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func NewEngine(data string) *Engine {
	e := &Engine{data: data, awake: make(chan bool, 1)}
	home, _ := os.UserHomeDir()
	for _, f := range []string{"jobs.json", "jobs.json.bak"} {
		b, err := os.ReadFile(filepath.Join(data, f))
		if err == nil && json.Unmarshal(b, e) == nil {
			break
		}
	}
	if e.Set.Dir == "" {
		e.Set.Dir = filepath.Join(home, "Downloads")
	}
	if e.Set.Max < 1 {
		e.Set.Max = 3
	}
	e.Set.defaults()
	for _, j := range e.Jobs {
		if j.State == "active" {
			j.State = "queued"
		}
		j.Speed, j.Conns = 0, 0
	}
	if e.Hist == nil { // finished before there was a history
		e.Hist = []Record{}
		for _, j := range e.Jobs {
			if j.State == "done" {
				e.record(j)
			}
		}
	}
	go keepAwake(e.awake)
	return e
}

// save writes atomically and keeps the previous file, so a power cut never loses the list.
func (e *Engine) save() {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	p := filepath.Join(e.data, "jobs.json")
	f, err := os.Create(p + ".tmp")
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	f.Close()
	if werr != nil || serr != nil {
		return
	}
	os.Rename(p, p+".bak")
	os.Rename(p+".tmp", p)
}

func (e *Engine) startAria() error {
	exe, _ := os.Executable()
	bin := filepath.Join(filepath.Dir(exe), "aria2c.exe")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	e.secret = randHex(16)
	e.rpc = fmt.Sprintf("http://127.0.0.1:%d/jsonrpc", port)
	// The secret goes through a file, not the command line, where every process could read it.
	conf := filepath.Join(e.data, "aria2.conf")
	if err := os.WriteFile(conf, []byte("rpc-secret="+e.secret+"\n"), 0600); err != nil {
		return err
	}
	cmd := exec.Command(bin, "--conf-path="+conf, "--enable-rpc", "--rpc-listen-port="+strconv.Itoa(port),
		"--stop-with-process="+strconv.Itoa(os.Getpid()), "--max-concurrent-downloads=64",
		"--file-allocation=none", "--disk-cache=64M", "--auto-save-interval=2", "--quiet=true",
		"--max-overall-download-limit="+strconv.Itoa(e.Set.Limit)+"K")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := cmd.Start(); err != nil {
		return err
	}
	e.aria, e.dead = cmd, make(chan struct{})
	go func(c *exec.Cmd, d chan struct{}) { c.Wait(); close(d) }(cmd, e.dead)
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if _, err := e.call("aria2.getVersion"); err == nil {
			return nil
		}
	}
	return fmt.Errorf("aria2 tidak menjawab")
}

var rpcClient = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}

func (e *Engine) call(method string, params ...any) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method,
		"params": append([]any{"token:" + e.secret}, params...)})
	res, err := rpcClient.Post(e.rpc, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var r struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		return nil, err
	}
	if r.Error != nil {
		return nil, fmt.Errorf("%s", r.Error.Message)
	}
	return r.Result, nil
}

func (e *Engine) start(j *Job) {
	opt := map[string]any{
		"dir": j.Dir, "out": j.Name, "continue": "true", "allow-overwrite": "false", "auto-file-renaming": "false",
		"split": strconv.Itoa(e.Set.Conns), "max-connection-per-server": strconv.Itoa(e.Set.Conns),
		"min-split-size": strconv.Itoa(e.Set.MinSplit) + "M",
		"max-tries":      "0", "retry-wait": strconv.Itoa(e.Set.Retry), "connect-timeout": "20", "timeout": "30",
		"lowest-speed-limit": "1K", "max-file-not-found": "5",
		"user-agent":         "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36",
		"max-download-limit": strconv.Itoa(j.Limit) + "K",
	}
	if e.Set.Agent != "" {
		opt["user-agent"] = e.Set.Agent
	}
	if e.Set.Proxy != "" {
		opt["all-proxy"] = e.Set.Proxy
	}
	if j.Limit > 0 || e.Set.Limit > 0 {
		delete(opt, "lowest-speed-limit") // a small limit must not look like a dead connection
	}
	if len(j.Headers) > 0 {
		opt["header"] = j.Headers
	}
	r, err := e.call("aria2.addUri", []string{j.URL}, opt)
	if err != nil {
		e.retry(j, err.Error())
		return
	}
	json.Unmarshal(r, &j.gid)
	j.State, j.Note = "active", ""
}

func (e *Engine) retry(j *Job, why string) {
	j.tries++
	wait := min(time.Duration(j.tries)*3*time.Second, 30*time.Second)
	j.State, j.gid, j.Speed, j.Conns = "queued", "", 0, 0
	j.next = time.Now().Add(wait)
	j.Note = "Menunggu koneksi, coba lagi otomatis (" + why + ")"
}

func (e *Engine) stop(j *Job) {
	if j.gid != "" {
		e.call("aria2.forceRemove", j.gid)
		for i := 0; i < 30; i++ { // wait until aria2 has let go of the file
			r, err := e.call("aria2.tellStatus", j.gid, []string{"status"})
			if err != nil || !strings.Contains(string(r), `"active"`) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		j.gid = ""
	}
	j.Speed, j.Conns = 0, 0
}

var refused = regexp.MustCompile(`status=(401|403|404|410)`)

func (e *Engine) poll(j *Job) {
	r, err := e.call("aria2.tellStatus", j.gid)
	if err != nil {
		e.retry(j, "mesin unduh dimulai ulang")
		return
	}
	var s struct{ Status, CompletedLength, TotalLength, DownloadSpeed, Connections, ErrorCode, ErrorMessage, Bitfield, NumPieces string }
	json.Unmarshal(r, &s)
	done, _ := strconv.ParseInt(s.CompletedLength, 10, 64)
	total, _ := strconv.ParseInt(s.TotalLength, 10, 64)
	if total > 0 { // while connecting aria2 reports 0: keep what we knew
		if done > j.Done {
			j.tries = 0
		}
		if done > j.Done && j.Done > 0 {
			e.Life += done - j.Done
		}
		j.Done, j.Total = done, total
		if n, _ := strconv.Atoi(s.NumPieces); n > 0 && s.Bitfield != "" {
			j.Pieces = pieceMap(s.Bitfield, n)
		}
	}
	j.Elapsed++
	j.Speed, _ = strconv.ParseInt(s.DownloadSpeed, 10, 64)
	j.Conns, _ = strconv.Atoi(s.Connections)
	j.Peak = max(j.Peak, j.Speed)
	switch s.Status {
	case "complete":
		j.State, j.gid, j.Headers, j.Speed, j.Conns, j.Note = "done", "", nil, 0, 0, ""
		j.Done, j.Pieces, j.Finished = j.Total, "", time.Now()
		e.record(j)
		if !e.Set.Quiet {
			notify("Unduhan selesai", j.Name)
		}
	case "error":
		j.gid, j.Speed, j.Conns = "", 0, 0
		switch {
		case refused.MatchString(s.ErrorMessage) || s.ErrorCode == "3" || s.ErrorCode == "24":
			j.State, j.Note = "expired", "Link ditolak server atau kedaluwarsa. Ambil link baru lalu pakai Ganti link; bagian yang sudah terunduh tetap dipakai."
		case s.ErrorCode == "8":
			j.State, j.Note = "error", "Server tidak mengizinkan lanjut dari tengah. Ganti link, atau hapus lalu unduh ulang."
		case s.ErrorCode == "9":
			j.State, j.Note = "error", "Disk penuh. Kosongkan ruang lalu Lanjutkan."
		case s.ErrorCode == "13":
			j.State, j.Note = "error", "Berkas dengan nama ini sudah ada."
		default:
			e.retry(j, "kode "+s.ErrorCode)
		}
	}
}

func (e *Engine) record(j *Job) {
	at := j.Finished
	if at.IsZero() {
		at = j.Added
	}
	e.Hist = append([]Record{{j.Name, j.Dir, j.URL, j.Total, j.Elapsed, j.Peak, at}}, e.Hist...)
	e.Hist = e.Hist[:min(len(e.Hist), 500)]
}

// pieceMap squeezes aria2's bit field into at most 160 cells, each 0 (empty) to 9 (full).
func pieceMap(field string, n int) string {
	cells := min(160, n)
	have, all := make([]int, cells), make([]int, cells)
	for i := 0; i < n && i/4 < len(field); i++ {
		v, err := strconv.ParseUint(field[i/4:i/4+1], 16, 8)
		if err != nil {
			return ""
		}
		c := i * cells / n
		all[c]++
		if v&(8>>(i%4)) != 0 {
			have[c]++
		}
	}
	out := make([]byte, cells)
	for c := range out {
		out[c] = byte('0' + have[c]*9/max(1, all[c]))
	}
	return string(out)
}

func (e *Engine) Run() {
	var saved time.Time
	busy := false
	for range time.Tick(time.Second) {
		e.mu.Lock()
		select {
		case <-e.dead:
			for _, j := range e.Jobs {
				if j.State == "active" {
					j.State, j.gid = "queued", ""
				}
			}
			e.startAria()
		default:
		}
		open := e.Set.open(time.Now())
		active := 0
		for _, j := range e.Jobs {
			if j.State == "active" {
				e.poll(j)
			}
			if j.State == "active" && !open {
				e.stop(j)
				j.State, j.Note = "queued", "Menunggu jadwal unduh ("+e.Set.From+")"
			}
			if j.State == "active" {
				active++
			}
		}
		waiting := false
		for _, j := range e.Jobs {
			if j.State != "queued" {
				continue
			}
			waiting = true
			if !open {
				j.Note = "Menunggu jadwal unduh (" + e.Set.From + ")"
			} else if active < e.Set.Max && time.Now().After(j.next) {
				e.start(j)
				if j.State == "active" {
					active++
				}
			}
		}
		if busy && active == 0 && !waiting && e.Set.After != "" {
			after(e.Set.After)
			e.Set.After = ""
			e.save()
		}
		busy = active > 0 || waiting
		var speed int64
		for _, j := range e.Jobs {
			speed += j.Speed
		}
		var pid int
		if e.aria != nil && e.aria.Process != nil {
			pid = e.aria.Process.Pid
		}
		e.meter.sample(speed, pid, e.Set.Dir)
		if busy && time.Since(saved) > 3*time.Second {
			e.save()
			saved = time.Now()
		}
		e.mu.Unlock()
		select {
		case e.awake <- busy && open && !e.Set.Sleepy:
		default:
		}
	}
}

// keepAwake stops Windows from sleeping while something downloads (the screen may still turn off).
func keepAwake(ch chan bool) {
	lockThread()
	set := syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")
	for on := range ch {
		flags := uintptr(0x80000000)
		if on {
			flags |= 1
		}
		set.Call(flags)
	}
}

func cleanHeaders(h []string) (out []string) {
	for _, s := range h {
		if strings.Contains(s, ":") && !strings.ContainsAny(s, "\r\n") {
			out = append(out, s)
		}
	}
	return
}

// probe asks for one byte to learn the real name and size.
func probe(raw string, headers []string) (name string, size int64, status int) {
	req, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/140.0")
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ":")
		req.Header.Set(k, strings.TrimSpace(v))
	}
	req.Header.Set("Range", "bytes=0-0")
	res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	status = res.StatusCode
	if status >= 400 {
		return
	}
	if _, p, err := mime.ParseMediaType(res.Header.Get("Content-Disposition")); err == nil {
		name = p["filename"]
	}
	if name == "" {
		name = path.Base(res.Request.URL.Path)
	}
	if _, after, ok := strings.Cut(res.Header.Get("Content-Range"), "/"); ok {
		size, _ = strconv.ParseInt(after, 10, 64)
	} else if status == 200 {
		size = max(0, res.ContentLength)
	}
	return
}

var badChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

func safeName(n string) string {
	n = strings.Trim(badChars.ReplaceAllString(n, "_"), " .")
	if len(n) > 180 {
		n = strings.ToValidUTF8(n[:150], "") + filepath.Ext(n)
	}
	if n == "" {
		n = "unduhan"
	}
	return n
}

func (e *Engine) freeName(dir, name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		p := filepath.Join(dir, name)
		_, err := os.Stat(p)
		taken := err == nil
		for _, j := range e.Jobs {
			if j.State != "done" && strings.EqualFold(filepath.Join(j.Dir, j.Name), p) {
				taken = true
			}
		}
		if !taken {
			return name
		}
		name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
	}
}

// same file = same server and path; the query is usually only a ticket that changes.
func fileKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if strings.Contains(u.Path, ".") {
		return u.Host + u.Path
	}
	return raw
}

type AddReq struct {
	URL     string   `json:"url"`
	Name    string   `json:"name"`
	Headers []string `json:"headers"`
	Partial string   `json:"partial"`
	Dir     string   `json:"dir"`
	Later   bool     `json:"later"`
	Strict  bool     `json:"strict"` // from a browser: only take over a link that really answers
}

func (e *Engine) Add(a AddReq) (*Job, error) {
	a.URL = strings.TrimSpace(a.URL)
	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ftp") {
		return nil, fmt.Errorf("link harus diawali http, https, atau ftp")
	}
	a.Headers = cleanHeaders(a.Headers)
	name, size, status := probe(a.URL, a.Headers)
	if a.Strict && status != 200 && status != 206 {
		return nil, fmt.Errorf("link tidak bisa diambil ulang (%d)", status)
	}
	if a.Name != "" {
		name = a.Name
	} else if name == "" || name == "." || name == "/" {
		name = path.Base(u.Path)
	}
	name = safeName(name)

	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.Jobs { // the same file again continues the old line instead of making a second one
		if j.State != "done" && fileKey(j.URL) == fileKey(a.URL) && (size == 0 || j.Total == 0 || size == j.Total) {
			e.stop(j)
			j.URL, j.State, j.next, j.tries, j.Note = a.URL, "queued", time.Time{}, 0, ""
			if len(a.Headers) > 0 {
				j.Headers = a.Headers
			}
			e.save()
			return j, nil
		}
	}
	dir := e.Set.Dir
	if filepath.IsAbs(a.Dir) {
		dir = filepath.Clean(a.Dir)
	} else if k := kind(name); e.Set.Sort && k != "" {
		dir = filepath.Join(dir, k)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	j := &Job{ID: randHex(8), URL: a.URL, Dir: dir, Name: e.freeName(dir, name), Headers: a.Headers,
		State: "queued", Total: size, Added: time.Now()}
	if status == 401 || status == 403 || status == 404 || status == 410 {
		j.State, j.Note = "expired", fmt.Sprintf("Server menolak link ini (%d). Ambil link baru lalu Ganti link.", status)
	}
	if a.Later && j.State == "queued" {
		j.State = "paused"
	}
	if a.Partial != "" {
		n, err := importPartial(strings.Trim(a.Partial, `" `), filepath.Join(j.Dir, j.Name), size)
		if err != nil {
			return nil, err
		}
		j.Done = n
	}
	e.Jobs = append([]*Job{j}, e.Jobs...)
	e.save()
	return j, nil
}

// importPartial copies a half file a browser left behind. The last 4 MB are dropped in case they were not fully written.
func importPartial(src, dst string, size int64) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("berkas setengah jadi tidak bisa dibuka: %w", err)
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return 0, err
	}
	n := st.Size() - 4<<20
	if size == 0 || st.Size() > size {
		return 0, fmt.Errorf("ukuran asli tidak diketahui atau berkas lebih besar dari sumbernya; tidak aman disambung")
	}
	if n <= 0 {
		return 0, nil
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, err
	}
	_, err = io.CopyN(out, in, n)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return 0, err
	}
	return n, nil
}

func (e *Engine) Act(id, action, value string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, j := range e.Jobs {
		if j.ID != id {
			continue
		}
		file := filepath.Join(j.Dir, j.Name)
		switch action {
		case "pause":
			if j.State != "done" {
				e.stop(j)
				j.State, j.Note = "paused", ""
			}
		case "resume":
			if j.State != "done" && j.State != "active" {
				j.State, j.next, j.tries, j.Note = "queued", time.Time{}, 0, ""
			}
		case "link":
			u, err := url.Parse(strings.TrimSpace(value))
			if err != nil || u.Host == "" || j.State == "done" {
				return fmt.Errorf("link tidak valid")
			}
			_, size, _ := probe(u.String(), j.Headers)
			if size > 0 && j.Total > 0 && size != j.Total {
				return fmt.Errorf("ukuran berkas di link baru berbeda; itu bukan berkas yang sama")
			}
			e.stop(j)
			j.URL, j.State, j.next, j.tries, j.Note = u.String(), "queued", time.Time{}, 0, ""
		case "top":
			e.Jobs = append([]*Job{j}, append(e.Jobs[:i:i], e.Jobs[i+1:]...)...)
		case "now":
			if j.State == "done" || j.State == "active" {
				break
			}
			j.State, j.next, j.tries, j.Note = "queued", time.Time{}, 0, ""
			e.Jobs = append([]*Job{j}, append(e.Jobs[:i:i], e.Jobs[i+1:]...)...)
			var running []*Job
			for _, o := range e.Jobs {
				if o.State == "active" {
					running = append(running, o)
				}
			}
			if len(running) >= e.Set.Max {
				last := running[len(running)-1]
				e.stop(last)
				last.State = "queued"
			}
		case "limit":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 {
				return fmt.Errorf("batas harus angka KB/s")
			}
			j.Limit = n
			if j.gid != "" {
				e.call("aria2.changeOption", j.gid, map[string]string{"max-download-limit": strconv.Itoa(n) + "K"})
			}
		case "remove", "delete":
			e.stop(j)
			if action == "delete" || j.State != "done" {
				os.Remove(file)
				os.Remove(file + ".aria2")
			}
			e.Jobs = append(e.Jobs[:i], e.Jobs[i+1:]...)
		case "open":
			if j.State == "done" {
				exec.Command("explorer.exe", file).Start()
			}
		case "folder":
			c := exec.Command("explorer.exe")
			c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe /select,"` + file + `"`}
			c.Start()
		case "hash":
			if j.State == "done" {
				j.SHA256 = "menghitung..."
				go e.hash(j, file)
			}
		}
		e.save()
		return nil
	}
	return fmt.Errorf("unduhan tidak ditemukan")
}

func (e *Engine) hash(j *Job, file string) {
	sum := "gagal dibaca"
	if f, err := os.Open(file); err == nil {
		h := sha256.New()
		if _, err := io.Copy(h, f); err == nil {
			sum = hex.EncodeToString(h.Sum(nil))
		}
		f.Close()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	j.SHA256 = sum
	e.save()
}

// Configure never restarts a running download: the speed limit changes live, the rest applies to the next start.
func (e *Engine) Configure(s Settings) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if filepath.IsAbs(s.Dir) {
		s.Dir = filepath.Clean(s.Dir)
	} else {
		s.Dir = e.Set.Dir
	}
	s.defaults()
	e.Set = s
	e.call("aria2.changeGlobalOption", map[string]string{"max-overall-download-limit": strconv.Itoa(s.Limit) + "K"})
	e.save()
}

func (e *Engine) Bulk(action string) {
	e.mu.Lock()
	ids := []string{}
	for _, j := range e.Jobs {
		if (j.State == "done") == (action == "remove") { // "remove" clears the finished lines only
			ids = append(ids, j.ID)
		}
	}
	if action == "history" {
		e.Hist, ids = []Record{}, nil
		e.save()
	}
	e.mu.Unlock()
	for _, id := range ids {
		if action == "pause" || action == "resume" || action == "remove" {
			e.Act(id, action, "")
		}
	}
}

// Shutdown lets aria2 write its control files before we go.
func (e *Engine) Shutdown() {
	e.mu.Lock()
	for _, j := range e.Jobs {
		if j.State == "active" {
			e.stop(j)
			j.State = "queued"
		}
	}
	e.save()
	e.call("aria2.shutdown")
	select {
	case <-e.dead:
	case <-time.After(5 * time.Second):
	}
	os.Exit(0)
}
