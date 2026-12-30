package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	iphlpapi = syscall.NewLazyDLL("iphlpapi.dll")
)

// Meter is what the home page draws; the last two minutes are kept so the graph is full when the window opens.
type Meter struct {
	CPU       int      `json:"cpu"`
	RAMUsed   uint64   `json:"ramUsed"`
	RAMTotal  uint64   `json:"ramTotal"`
	DiskFree  uint64   `json:"diskFree"`
	DiskTotal uint64   `json:"diskTotal"`
	Peak      int64    `json:"peak"`
	History   []Sample `json:"history"`

	Drives []Drive `json:"drives"`

	ticks                    int
	idle, total, read, write uint64
	in, out                  map[string]uint32
}

type Drive struct {
	Root  string `json:"root"`
	Label string `json:"label"`
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
}

// drives lists the fixed and removable disks with their room.
func drives() (out []Drive) {
	mask, _, _ := kernel32.NewProc("GetLogicalDrives").Call()
	for i := 0; i < 26; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		p, _ := syscall.UTF16PtrFromString(root)
		if t, _, _ := kernel32.NewProc("GetDriveTypeW").Call(uintptr(unsafe.Pointer(p))); t != 2 && t != 3 {
			continue
		}
		var free, total uint64
		if r, _, _ := kernel32.NewProc("GetDiskFreeSpaceExW").Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)), 0); r == 0 || total == 0 {
			continue
		}
		var name [64]uint16
		kernel32.NewProc("GetVolumeInformationW").Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&name[0])), 64, 0, 0, 0, 0, 0)
		out = append(out, Drive{root, syscall.UTF16ToString(name[:]), free, total})
	}
	return
}

type Sample struct {
	Down  int64 `json:"d"` // our downloads
	Write int64 `json:"w"` // disk writes of the engine
	Read  int64 `json:"r"`
	In    int64 `json:"i"` // the whole laptop
	Out   int64 `json:"o"`
}

func (m *Meter) sample(speed int64, pid int, dir string) {
	var s Sample
	s.Down = speed
	if m.ticks%10 == 0 {
		m.Drives = drives()
	}
	m.ticks++
	m.Peak = max(m.Peak, speed)

	var idle, kern, user syscall.Filetime
	if r, _, _ := kernel32.NewProc("GetSystemTimes").Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kern)), uintptr(unsafe.Pointer(&user))); r != 0 {
		f := func(t syscall.Filetime) uint64 { return uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime) }
		i, t := f(idle), f(kern)+f(user)
		if m.total > 0 && t > m.total {
			m.CPU = int(100 - (i-m.idle)*100/(t-m.total))
		}
		m.idle, m.total = i, t
	}
	var mem struct {
		Length, Load                                                    uint32
		Total, Avail, PageTotal, PageAvail, VirtTotal, VirtAvail, Extra uint64
	}
	mem.Length = uint32(unsafe.Sizeof(mem))
	if r, _, _ := kernel32.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&mem))); r != 0 {
		m.RAMTotal, m.RAMUsed = mem.Total, mem.Total-mem.Avail
	}
	if p, err := syscall.UTF16PtrFromString(dir); err == nil {
		var free, total uint64
		if r, _, _ := kernel32.NewProc("GetDiskFreeSpaceExW").Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)), 0); r != 0 {
			m.DiskFree, m.DiskTotal = free, total
		}
	}
	if h, err := syscall.OpenProcess(0x1000, false, uint32(pid)); err == nil {
		var io struct{ ReadOps, WriteOps, OtherOps, Read, Write, Other uint64 }
		if r, _, _ := kernel32.NewProc("GetProcessIoCounters").Call(uintptr(h), uintptr(unsafe.Pointer(&io))); r != 0 {
			if io.Write >= m.write && m.write > 0 {
				s.Write = int64(io.Write - m.write)
			}
			if io.Read >= m.read && m.read > 0 {
				s.Read = int64(io.Read - m.read)
			}
			m.read, m.write = io.Read, io.Write
		}
		syscall.CloseHandle(h)
	}
	s.In, s.Out = m.network()
	m.History = append(m.History, s)
	m.History = m.History[max(0, len(m.History)-120):]
}

// network adds up the Ethernet and Wi-Fi adapters. Filter drivers list one adapter several times, so one per hardware address.
func (m *Meter) network() (in, out int64) {
	get := iphlpapi.NewProc("GetIfTable")
	var size uint32
	get.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if size < 4 {
		return
	}
	buf := make([]byte, size)
	if r, _, _ := get.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0); r != 0 {
		return
	}
	const row = 860
	nowIn, nowOut := map[string]uint32{}, map[string]uint32{}
	le := binary.LittleEndian
	for i := 0; i < int(le.Uint32(buf)) && 4+(i+1)*row <= len(buf); i++ {
		b := buf[4+i*row:]
		if t := le.Uint32(b[516:]); (t != 6 && t != 71) || le.Uint32(b[544:]) != 5 {
			continue
		}
		mac := string(b[532:538])
		nowIn[mac] = max(nowIn[mac], le.Uint32(b[552:]))
		nowOut[mac] = max(nowOut[mac], le.Uint32(b[576:]))
	}
	for mac, v := range nowIn {
		if old, ok := m.in[mac]; ok {
			in += int64(v - old) // the counter is 32 bit and wraps; unsigned subtraction handles it
			out += int64(nowOut[mac] - m.out[mac])
		}
	}
	m.in, m.out = nowIn, nowOut
	return
}

func hidden(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c
}

// powershell runs a fixed script; anything from outside goes in through the environment, never into the script text.
func powershell(script string, env ...string) *exec.Cmd {
	c := hidden("powershell.exe", "-NoProfile", "-STA", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+script)
	c.Env = append(os.Environ(), env...)
	return c
}

func notify(title, text string) {
	exe, _ := os.Executable()
	c := powershell(`Add-Type -AssemblyName System.Windows.Forms,System.Drawing; $n=New-Object Windows.Forms.NotifyIcon; $n.Icon=[Drawing.Icon]::ExtractAssociatedIcon($env:CEO_EXE); $n.Visible=$true; $n.ShowBalloonTip(5000,$env:CEO_T,$env:CEO_M,'Info'); Start-Sleep 6; $n.Dispose()`,
		"CEO_T="+title, "CEO_M="+text, "CEO_EXE="+exe)
	if c.Start() == nil {
		go c.Wait()
	}
}

func pickFolder() string {
	b, _ := powershell(`Add-Type -AssemblyName System.Windows.Forms; $o=New-Object Windows.Forms.Form -Property @{TopMost=$true}; $d=New-Object Windows.Forms.FolderBrowserDialog; if($d.ShowDialog($o) -eq 'OK'){$d.SelectedPath}`).Output()
	return strings.TrimSpace(string(b))
}

func after(what string) {
	switch what {
	case "shutdown":
		hidden("shutdown.exe", "/s", "/t", "90", "/c", "Ceo Downloader: semua unduhan selesai").Run()
	case "sleep":
		notify("Semua unduhan selesai", "Laptop akan tidur dalam 1 menit")
		time.AfterFunc(time.Minute, func() {
			syscall.NewLazyDLL("powrprof.dll").NewProc("SetSuspendState").Call(0, 0, 0)
		})
	}
}

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

func autostart() bool { return hidden("reg.exe", "query", runKey, "/v", "CeoDownloader").Run() == nil }

func setAutostart(on bool) {
	if !on {
		hidden("reg.exe", "delete", runKey, "/v", "CeoDownloader", "/f").Run()
		return
	}
	exe, _ := os.Executable()
	hidden("reg.exe", "add", runKey, "/v", "CeoDownloader", "/d", fmt.Sprintf(`"%s" --background`, exe), "/f").Run()
}

var kinds = map[string]string{}

func init() {
	for k, v := range map[string]string{
		"Video": "mp4 mkv avi mov webm flv m4v ts", "Musik": "mp3 flac wav m4a ogg aac opus",
		"Gambar": "jpg jpeg png gif webp svg heic bmp psd", "Dokumen": "pdf doc docx xls xlsx ppt pptx txt epub csv",
		"Arsip": "zip rar 7z gz tar xz bz2", "Program": "exe msi msix apk dmg appx",
		"Disk Image": "iso img vhd vhdx",
	} {
		for _, ext := range strings.Fields(v) {
			kinds["."+ext] = k
		}
	}
}

func kind(name string) string { return kinds[strings.ToLower(filepath.Ext(name))] }

type File struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Kind     string    `json:"kind"`
	Leftover bool      `json:"leftover"` // a half download nobody is working on
}

func (e *Engine) folders() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{strings.ToLower(e.Set.Dir): true}
	out := []string{e.Set.Dir}
	add := func(d string) {
		if !seen[strings.ToLower(d)] {
			seen[strings.ToLower(d)], out = true, append(out, d)
		}
	}
	for _, j := range e.Jobs {
		add(j.Dir)
	}
	if e.Set.Sort {
		for _, k := range kinds {
			add(filepath.Join(e.Set.Dir, k))
		}
	}
	return out
}

// inUse holds the files of unfinished lines: they are never offered for deleting.
func (e *Engine) inUse() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := map[string]bool{}
	for _, j := range e.Jobs {
		if j.State != "done" {
			p := strings.ToLower(filepath.Join(j.Dir, j.Name))
			m[p], m[p+".aria2"] = true, true
		}
	}
	return m
}

func (e *Engine) Storage() map[string]any {
	used, files := e.inUse(), []File{}
	byKind := map[string]int64{}
	for _, d := range e.folders() {
		list, _ := os.ReadDir(d)
		have := map[string]bool{}
		for _, f := range list {
			have[strings.ToLower(f.Name())] = true
		}
		for _, f := range list {
			st, err := f.Info()
			p := filepath.Join(d, f.Name())
			if err != nil || f.IsDir() || used[strings.ToLower(p)] || strings.EqualFold(f.Name(), "desktop.ini") {
				continue
			}
			low := strings.ToLower(f.Name())
			left := strings.HasSuffix(low, ".crdownload") || strings.HasSuffix(low, ".part") || strings.HasSuffix(low, ".aria2") || have[low+".aria2"]
			k := kind(low)
			if left {
				k = "Sisa unduhan"
			} else if k == "" {
				k = "Lainnya"
			}
			byKind[k] += st.Size()
			files = append(files, File{p, st.Size(), st.ModTime(), k, left})
		}
	}
	sort.Slice(files, func(a, b int) bool { return files[a].Size > files[b].Size })
	return map[string]any{"kinds": byKind, "files": files[:min(len(files), 200)], "count": len(files)}
}

// Recycle moves one file of a download folder to the recycle bin.
func (e *Engine) Recycle(p string) error {
	p = filepath.Clean(p)
	ok := false
	for _, d := range e.folders() {
		ok = ok || strings.EqualFold(filepath.Dir(p), filepath.Clean(d))
	}
	if st, err := os.Stat(p); !ok || err != nil || st.IsDir() || e.inUse()[strings.ToLower(p)] {
		return fmt.Errorf("berkas ini tidak bisa dihapus dari sini")
	}
	return powershell(`Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($env:CEO_F,'OnlyErrorDialogs','SendToRecycleBin')`, "CEO_F="+p).Run()
}
