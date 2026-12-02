package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const version = "5.23"
const updateRepo = "wisewhisper/wisewhisper.github.io"
const manifestURL = "https://raw.githubusercontent.com/wisewhisper/wisewhisper.github.io/main/wise-whisper-updates/manifest.json"
const defaultPort = "127.0.0.1:39257"
const prefix = "http://127.0.0.1:39257"
const maxJSON = 15 << 20
const maxEXE = 60 << 20

//go:embed app.html updater.exe
var assets embed.FS

type manifest struct {
	Version  string `json:"version"`
	AssetURL string `json:"asset_url"`
	SHA256   string `json:"sha256"`
	Notes    string `json:"notes"`
}

type result struct {
	Ok            bool   `json:"ok"`
	Error         string `json:"error,omitempty"`
	Folder        string `json:"folder,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Removed       int    `json:"removed,omitempty"`
	Remaining     int    `json:"remaining,omitempty"`
	Version       string `json:"version,omitempty"`
	LatestVersion string `json:"latest_version,omitempty"`
	Available     bool   `json:"available,omitempty"`
	Message       string `json:"message,omitempty"`
	Repository    string `json:"repository,omitempty"`
	Connected     bool   `json:"connected,omitempty"`
}

type app struct {
	mu        sync.Mutex
	token     string
	home      string
	exe       string
	last      manifest
	staged    string
	base      string
	alternate bool
	logFile   *os.File
}

var httpClient = &http.Client{Timeout: 18 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) > 6 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" {
		return errors.New("only HTTPS allowed")
	}
	h := strings.ToLower(req.URL.Hostname())
	if h != "github.com" && h != "objects.githubusercontent.com" && h != "release-assets.githubusercontent.com" && h != "raw.githubusercontent.com" {
		return errors.New("unexpected download host")
	}
	return nil
}}

func respond(w http.ResponseWriter, status int, body result) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
func fail(w http.ResponseWriter, e error) { respond(w, 400, result{Ok: false, Error: e.Error()}) }
func validVersion(x string) bool          { return regexp.MustCompile(`^\d+\.\d+(?:\.\d+)?$`).MatchString(x) }
func cmpVersion(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var ai, bi int
		if i < len(as) {
			ai, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bi, _ = strconv.Atoi(bs[i])
		}
		if ai > bi {
			return 1
		}
		if ai < bi {
			return -1
		}
	}
	return 0
}
func (a *app) fetchManifest() (manifest, error) {
	req, _ := http.NewRequest("GET", manifestURL, nil)
	req.Header.Set("User-Agent", "WiseWhisper-updater/"+version)
	res, e := httpClient.Do(req)
	if e != nil {
		return manifest{}, e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return manifest{}, fmt.Errorf("배포 정보를 읽을 수 없습니다 (HTTP %d)", res.StatusCode)
	}
	var m manifest
	d := json.NewDecoder(io.LimitReader(res.Body, 10000))
	d.DisallowUnknownFields()
	if e = d.Decode(&m); e != nil {
		return manifest{}, fmt.Errorf("배포정보 오류: %w", e)
	}
	if !validVersion(m.Version) {
		return manifest{}, errors.New("버전 정보 오류")
	}
	// Official GitHub release source only. SHA protects a release download from accidental corruption.
	u := "https://github.com/" + updateRepo + "/releases/download/v" + m.Version + "/WiseWhisper_v" + strings.ReplaceAll(m.Version, ".", "_") + ".exe"
	if m.AssetURL != u {
		return manifest{}, errors.New("승인된 배포 주소가 아닙니다")
	}
	if len(m.SHA256) != 64 {
		return manifest{}, errors.New("업데이트 검증값이 없습니다")
	}
	if _, e = hex.DecodeString(m.SHA256); e != nil {
		return manifest{}, errors.New("업데이트 검증값이 잘못되었습니다")
	}
	return m, nil
}
func (a *app) getUpdate() (manifest, bool, error) {
	m, e := a.fetchManifest()
	if e != nil {
		return manifest{}, false, e
	}
	avail := cmpVersion(m.Version, version) > 0
	a.mu.Lock()
	a.last = m
	a.mu.Unlock()
	return m, avail, nil
}
func safePath(dir, sub string) string { return filepath.Join(dir, sub) }
func (a *app) download(m manifest) (string, error) {
	dir := safePath(a.home, "updates")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	target := safePath(dir, "WiseWhisper_v"+strings.ReplaceAll(m.Version, ".", "_")+".exe")
	if data, e := os.Open(target); e == nil {
		h := sha256.New()
		_, _ = io.Copy(h, data)
		_ = data.Close()
		if strings.EqualFold(hex.EncodeToString(h.Sum(nil)), m.SHA256) {
			return target, nil
		}
	}
	part := target + ".download"
	_ = os.Remove(part)
	req, _ := http.NewRequest("GET", m.AssetURL, nil)
	req.Header.Set("User-Agent", "WiseWhisper-updater/"+version)
	resp, e := httpClient.Do(req)
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("다운로드 실패 (HTTP %d)", resp.StatusCode)
	}
	if resp.ContentLength > maxEXE {
		return "", errors.New("파일 크기가 제한을 초과합니다")
	}
	f, e := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", e
	}
	h := sha256.New()
	n, readErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxEXE+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || n > maxEXE {
		_ = os.Remove(part)
		return "", errors.New("업데이트 다운로드 실패")
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), m.SHA256) {
		_ = os.Remove(part)
		return "", errors.New("SHA-256 검증 실패, 업데이트 취소")
	}
	if !isPE(part) {
		_ = os.Remove(part)
		return "", errors.New("실행파일 형식 오류")
	}
	_ = os.Remove(target)
	if e = os.Rename(part, target); e != nil {
		return "", e
	}
	return target, nil
}
func isPE(p string) bool {
	f, e := os.Open(p)
	if e != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 2)
	n, _ := f.Read(b)
	return n == 2 && string(b) == "MZ"
}
func openWithSystem(path string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path).Start()
}
func (a *app) backupFile(b []byte) (string, error) {
	var j map[string]any
	if len(b) == 0 || !json.Valid(b) {
		return "", errors.New("백업 자료는 JSON 형식이어야 합니다")
	}
	if e := json.Unmarshal(b, &j); e != nil {
		return "", e
	}
	folder := safePath(a.home, "Backups")
	if e := os.MkdirAll(folder, 0700); e != nil {
		return "", e
	}
	fn := fmt.Sprintf("WiseWhisper_%s_%d.json", time.Now().Format("2006-01-02_150405.000"), time.Now().UnixNano()%100000)
	tmp := filepath.Join(folder, "."+fn+".tmp")
	if e := os.WriteFile(tmp, b, 0600); e != nil {
		return "", e
	}
	if e := os.Rename(tmp, filepath.Join(folder, fn)); e != nil {
		_ = os.Remove(tmp)
		return "", e
	}
	return folder, nil
}
func (a *app) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" || r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, e := assets.ReadFile("app.html")
	if e != nil {
		http.Error(w, "internal asset unavailable", 500)
		return
	}
	h := strings.ReplaceAll(string(b), "__WW_LOCAL_TOKEN__", a.token)
	if a.alternate {
		notice := `<div role="alert" style="background:#fff1d6;color:#713f12;border:2px solid #d88910;font-weight:700;padding:16px;margin:10px 16px;border-radius:10px;line-height:1.6">⚠ 임시 실행 모드 — 기존 포트가 다른 프로그램에 의해 사용 중입니다. 이 화면의 브라우저 저장소는 기존 기록과 별도입니다. 기존 기록이 보이지 않으면 기본설정에서 JSON 백업을 불러오세요. 기존 기록이 삭제된 것은 아닙니다. 기존 포트 문제가 해결될 때까지 이 창에서 새 기록을 입력하지 않는 것을 권장합니다.</div>`
		h = strings.Replace(h, "</header>", "</header>"+notice, 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-WiseWhisper-Version", version)
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	_, _ = io.WriteString(w, h)
}
func (a *app) api(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.Header.Get("X-WW-Token") != a.token || r.Header.Get("Origin") != a.base {
		respond(w, 403, result{Ok: false, Error: "요청 인증 실패"})
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", a.base)
	w.Header().Set("Cache-Control", "no-store")
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	switch path {
	case "backup":
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSON))
		if e != nil {
			fail(w, e)
			return
		}
		folder, e := a.backupFile(b)
		if e != nil {
			fail(w, e)
			return
		}
		respond(w, 200, result{Ok: true, Folder: folder})
	case "backup-folder":
		folder := safePath(a.home, "Backups")
		_ = os.MkdirAll(folder, 0700)
		if e := openWithSystem(folder); e != nil {
			fail(w, e)
			return
		}
		respond(w, 200, result{Ok: true, Folder: folder})
	case "print":
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 5<<20))
		if e != nil {
			fail(w, e)
			return
		}
		if len(b) < 4 || string(b[:2]) != "PK" {
			fail(w, errors.New("한글 문서 형식이 잘못되었습니다"))
			return
		}
		dir := safePath(a.home, "Print")
		if e = os.MkdirAll(dir, 0700); e != nil {
			fail(w, e)
			return
		}
		filename := filepath.Join(dir, fmt.Sprintf("통보서_%s_%d.hwpx", time.Now().Format("20060102_150405"), time.Now().UnixNano()%100000))
		if e = os.WriteFile(filename, b, 0600); e != nil {
			fail(w, e)
			return
		}
		if e = openWithSystem(filename); e != nil {
			fail(w, e)
			return
		}
		respond(w, 200, result{Ok: true, Mode: "open"})
	case "cleanup":
		dir := safePath(a.home, "Print")
		entries, _ := os.ReadDir(dir)
		n, rem := 0, 0
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".hwpx") {
				continue
			}
			p := filepath.Join(dir, entry.Name())
			info, e := entry.Info()
			if e != nil {
				continue
			}
			if time.Since(info.ModTime()) < time.Minute {
				rem++
				continue
			}
			if e = os.Remove(p); e == nil {
				n++
			} else {
				rem++
			}
		}
		respond(w, 200, result{Ok: true, Removed: n, Remaining: rem})
	case "update-status":
		respond(w, 200, result{Ok: true, Connected: true, Repository: updateRepo, Version: version})
	case "update-check":
		m, avail, e := a.getUpdate()
		if e != nil {
			respond(w, 200, result{Ok: true, Message: "업데이트 정보 확인 불가 (오프라인 또는 배포 정보 없음). 기존 프로그램은 정상 사용할 수 있습니다: " + e.Error()})
			return
		}
		msg := "현재 최신 버전을 사용하고 있습니다."
		if avail {
			msg = fmt.Sprintf("최신 버전 v%s을 설치할 수 있습니다. %s", m.Version, m.Notes)
		}
		respond(w, 200, result{Ok: true, Available: avail, LatestVersion: m.Version, Message: msg})
	case "update-download":
		m, avail, e := a.getUpdate()
		if e != nil {
			fail(w, e)
			return
		}
		if !avail {
			fail(w, errors.New("새 버전이 없습니다"))
			return
		}
		target, e := a.download(m)
		if e != nil {
			fail(w, e)
			return
		}
		a.mu.Lock()
		a.staged = target
		a.last = m
		a.mu.Unlock()
		respond(w, 200, result{Ok: true, Version: m.Version})
	case "update-install":
		a.mu.Lock()
		m, staged := a.last, a.staged
		a.mu.Unlock()
		if !validVersion(m.Version) || cmpVersion(m.Version, version) <= 0 || staged == "" {
			fail(w, errors.New("설치할 새 버전이 없습니다. 다운로드 후 진행하세요"))
			return
		}
		if !isPE(staged) {
			fail(w, errors.New("다운로드 실행파일 검증 실패"))
			return
		}
		cur, e := os.Executable()
		if e != nil {
			fail(w, e)
			return
		}
		// Updating unpackaged go-run/test instance forbidden; updater EXE is embedded.
		if runtime.GOOS != "windows" || !isPE(cur) {
			fail(w, errors.New("Windows EXE에서만 설치할 수 있습니다"))
			return
		}
		b, e := assets.ReadFile("updater.exe")
		if e != nil {
			fail(w, e)
			return
		}
		helper := safePath(a.home, "updates/updater.exe")
		if e = os.WriteFile(helper, b, 0700); e != nil {
			fail(w, e)
			return
		}
		cmd := exec.Command(helper, "--pid", strconv.Itoa(os.Getpid()), "--target", cur, "--staged", staged, "--sha256", m.SHA256)
		if e = cmd.Start(); e != nil {
			fail(w, e)
			return
		}
		_ = cmd.Process.Release()
		respond(w, 200, result{Ok: true, Message: "교체를 시작했습니다"})
		go func() { time.Sleep(400 * time.Millisecond); os.Exit(0) }()
	case "exit":
		respond(w, 200, result{Ok: true})
		go func() { time.Sleep(300 * time.Millisecond); os.Exit(0) }()
	default:
		http.NotFound(w, r)
	}
}
func createToken() string {
	b := make([]byte, 24)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func messageBox(title, body string, typ uintptr) int {
	if runtime.GOOS != "windows" {
		log.Printf("%s: %s", title, body)
		return 0
	}
	t, _ := syscall.UTF16PtrFromString(title)
	b, _ := syscall.UTF16PtrFromString(body)
	user := syscall.NewLazyDLL("user32.dll")
	proc := user.NewProc("MessageBoxW")
	ret, _, _ := proc.Call(0, uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(t)), typ)
	return int(ret)
}
func infoLog(a *app, msg string) {
	log.Print(msg)
	if a.logFile != nil {
		_, _ = fmt.Fprintln(a.logFile, time.Now().Format("2006-01-02 15:04:05"), msg)
	}
}
func identifyOld() (string, bool) {
	cl := &http.Client{Timeout: 2500 * time.Millisecond}
	res, e := cl.Get(prefix + "/?ww_probe=1")
	if e != nil {
		return "", false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), "text/html") {
		return "", false
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if e != nil {
		return "", false
	}
	if !bytes.Contains(b, []byte("WiseWhisper")) {
		return "", false
	}
	// Only send a stop request to a WiseWhisper server that has the same token-protected local API.
	m := regexp.MustCompile(`NATIVE_TOKEN=['"]([a-f0-9]{48})['"]`).FindSubmatch(b)
	if len(m) == 2 {
		return string(m[1]), true
	}
	return "", true
}
func gracefulStop(token string) error {
	req, e := http.NewRequest("POST", prefix+"/api/exit", bytes.NewReader(nil))
	if e != nil {
		return e
	}
	req.Header.Set("X-WW-Token", token)
	req.Header.Set("Origin", prefix)
	client := &http.Client{Timeout: 3 * time.Second}
	res, e := client.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("종료 요청 실패: HTTP %d", res.StatusCode)
	}
	var v struct {
		Ok bool `json:"ok"`
	}
	if e = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&v); e != nil || !v.Ok {
		return errors.New("이전 프로그램의 종료 확인 실패")
	}
	return nil
}
func startupListener(a *app) (net.Listener, error) {
	l, e := net.Listen("tcp", defaultPort)
	if e == nil {
		a.base = prefix
		return l, nil
	}
	infoLog(a, "포트 39257 사용 중: "+e.Error())
	token, old := identifyOld()
	if old && token != "" {
		choice := messageBox("WiseWhisper v5.21 — 이전 버전 감지", "이전 WiseWhisper 프로그램이 이미 실행 중입니다.\n\n[예] 기존 프로그램을 정상 종료하고 v5.21을 실행합니다.\n[아니오] 기존 프로그램을 유지하고 종료합니다.\n\n※ 저장하지 않은 입력은 사라질 수 있으므로 기존 화면의 작업을 먼저 저장해 주세요.", 0x24) // MB_ICONQUESTION | MB_YESNO
		if choice != 6 {
			return nil, errors.New("사용자가 이전 버전 종료를 취소했습니다")
		}
		if e := gracefulStop(token); e == nil {
			for i := 0; i < 30; i++ {
				time.Sleep(250 * time.Millisecond)
				l, e = net.Listen("tcp", defaultPort)
				if e == nil {
					a.base = prefix
					infoLog(a, "이전 WiseWhisper 종료 후 39257 포트 확보")
					return l, nil
				}
			}
		} else {
			infoLog(a, "이전 프로그램 정상 종료 실패: "+e.Error())
		}
	}
	// Do not terminate arbitrary other processes or automatically swap browser storage origins.
	text := "WiseWhisper의 기본 실행 주소(39257)가 사용 중이어서 시작하지 못했습니다.\n\n" +
		"[예] 임시 주소로 실행 — 기존 기록은 자동으로 보이지 않으며 JSON 백업을 복원해야 합니다.\n" +
		"[아니오] 종료하고 점유 중인 프로그램을 확인합니다.\n\n" +
		"임시 실행으로 입력한 기록은 기존 주소의 기록과 자동 합쳐지지 않습니다."
	if old {
		text = "기존 WiseWhisper의 정상 종료에 실패했습니다.\n\n" + text
	}
	choice := messageBox("WiseWhisper v5.21 — 포트 사용 중", text, 0x34) // warning + yes/no
	if choice != 6 {
		return nil, errors.New("포트 충돌로 인한 실행 취소")
	}
	l, e = net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return nil, fmt.Errorf("대체 포트 실행 실패: %w", e)
	}
	a.base = "http://" + l.Addr().String()
	a.alternate = true
	infoLog(a, "임시 포트 실행: "+a.base)
	return l, nil
}
func main() {
	dir, e := os.UserConfigDir()
	if e != nil {
		dir = os.TempDir()
	}
	home := filepath.Join(dir, "WiseWhisper")
	if e = os.MkdirAll(home, 0700); e != nil {
		messageBox("WiseWhisper 실행 오류", "데이터 폴더 생성 실패: "+e.Error(), 0x10)
		return
	}
	exe, _ := os.Executable()
	a := &app{home: home, exe: exe, token: createToken(), base: prefix}
	logDir := filepath.Join(home, "Logs")
	_ = os.MkdirAll(logDir, 0700)
	lf, e := os.OpenFile(filepath.Join(logDir, "launch.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e == nil {
		a.logFile = lf
		defer lf.Close()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.serve)
	mux.HandleFunc("/api/", a.api)
	listener, e := startupListener(a)
	if e != nil {
		infoLog(a, "실행 중단: "+e.Error())
		return
	}
	defer listener.Close()
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		time.Sleep(350 * time.Millisecond)
		url := fmt.Sprintf("%s/?ww_version=%s&launch=%d", a.base, version, time.Now().UnixNano())
		if e := openWithSystem(url); e != nil {
			infoLog(a, "브라우저 열기 실패: "+e.Error())
			messageBox("WiseWhisper v5.21", "브라우저를 열 수 없습니다. Edge 또는 Chrome 주소창에 "+a.base+" 를 입력하세요.", 0x40)
		}
	}()
	infoLog(a, "WiseWhisper v5.21 시작 "+a.base)
	if e = srv.Serve(listener); e != nil && e != http.ErrServerClosed {
		infoLog(a, "서버 종료: "+e.Error())
	}
}