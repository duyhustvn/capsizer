package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// PprofMemStats lưu các chỉ số runtime.MemStats trích xuất từ /debug/vars (nếu ứng dụng Go có bật expvar).
type PprofMemStats struct {
	AllocMB       float64
	HeapInuseMB   float64
	HeapObjects   uint64
	SysMB         float64
	NextGCMB      float64
	NumGC         uint32
	PauseTotalMs  float64
	GCCPUFraction float64
}

// PprofResult tổng hợp kết quả thu thập và hậu xử lý Go pprof trong Pha 2.
type PprofResult struct {
	Dir            string
	SummaryPath    string
	SummaryBlock   string
	Files          []string
	SVGs           []string
	Warnings       []string
	GoroutineCount int
	MemStats       *PprofMemStats
}

// parsePprofProfiles chuẩn hóa danh sách loại profile cần thu thập từ cấu hình PPROF_PROFILES.
func parsePprofProfiles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		raw = "cpu,heap,goroutine,mutex,block"
	}
	parts := strings.Split(strings.ReplaceAll(raw, " ", ","), ",")
	seen := make(map[string]bool)
	var ordered []string
	hasCPU := false
	hasTrace := false

	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		switch p {
		case "":
			continue
		case "profile", "cpu":
			p = "cpu"
		case "mem", "memory", "heap":
			p = "heap"
		case "alloc", "allocs":
			p = "allocs"
		case "goroutine", "goroutines":
			p = "goroutine"
		case "mutex":
			p = "mutex"
		case "block":
			p = "block"
		case "thread", "threads", "threadcreate":
			p = "threadcreate"
		case "trace":
			p = "trace"
		default:
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if p == "cpu" {
			hasCPU = true
		} else if p == "trace" {
			hasTrace = true
		} else {
			ordered = append(ordered, p)
		}
	}

	// Sắp xếp thứ tự tối ưu: CPU sampling trước -> các snapshot tức thời (heap/goroutine/mutex/block) -> trace cuối cùng
	var result []string
	if hasCPU {
		result = append(result, "cpu")
	}
	result = append(result, ordered...)
	if hasTrace {
		result = append(result, "trace")
	}
	if len(result) == 0 {
		return []string{"cpu", "heap", "goroutine", "mutex", "block"}
	}
	return result
}

func hasPprofProfile(profiles []string, target string) bool {
	for _, p := range profiles {
		if p == target {
			return true
		}
	}
	return false
}

// pprofBaseURL trả về URL gốc tới Go net/http/pprof (mặc định http://127.0.0.1:6060/debug/pprof).
func (r *Runner) pprofBaseURL() string {
	if u := strings.TrimSpace(r.cfg.PprofURL); u != "" {
		return strings.TrimRight(u, "/")
	}
	port := r.cfg.PprofPort
	if port <= 0 {
		port = 6060
	}
	path := normalizePathPrefix(r.cfg.PprofPath, "/debug/pprof")
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
}

func (r *Runner) pprofVarsURL() string {
	u, err := url.Parse(r.pprofBaseURL())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s/debug/vars", u.Scheme, u.Host)
}

// shouldFetchPprofDirect xác định nên gọi HTTP trực tiếp từ Machine 1 hay gọi từ bên trong Pod qua /tmp/probe.
// Khi có K8sPod và URL là localhost/127.0.0.1 (chuẩn bảo mật expose pprof nội bộ Pod), luôn gọi từ bên trong Pod.
func (r *Runner) shouldFetchPprofDirect() bool {
	if r.cfg.K8sPod == "" {
		return true
	}
	if strings.TrimSpace(r.cfg.PprofURL) != "" {
		if u, err := url.Parse(r.cfg.PprofURL); err == nil {
			host := strings.ToLower(u.Hostname())
			if host != "" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
				return true
			}
		}
	}
	return false
}

func (r *Runner) pprofCPUSeconds(defaultSec int) int {
	if r.cfg.PprofSeconds > 0 {
		return r.cfg.PprofSeconds
	}
	if defaultSec > 0 {
		return defaultSec
	}
	return 30
}

// estimatePprofDuration ước tính tổng thời lượng (giây) để thu thập trọn bộ pprof đã cấu hình.
func (r *Runner) estimatePprofDuration(defaultCPU int) int {
	profiles := parsePprofProfiles(r.cfg.PprofProfiles)
	total := 8 // buffer cho các snapshot tức thời (heap, goroutine, mutex, block, vars)
	if hasPprofProfile(profiles, "cpu") {
		total += r.pprofCPUSeconds(defaultCPU) + 4
	}
	if hasPprofProfile(profiles, "trace") {
		traceSec := r.cfg.PprofTraceSeconds
		if traceSec <= 0 {
			traceSec = 5
		}
		total += traceSec + 4
	}
	return total
}

// fetchPprofBytes tải dữ liệu pprof (nhị phân .pb.gz hoặc text) từ ứng dụng Go.
func (r *Runner) fetchPprofBytes(ctx context.Context, execContainer, targetURL string, timeoutSec int) ([]byte, error) {
	if timeoutSec <= 0 {
		timeoutSec = 30
	}

	if r.shouldFetchPprofDirect() {
		return fetchHTTPDirect(ctx, targetURL, time.Duration(timeoutSec)*time.Second, r.cfg.PprofHeaders)
	}

	// Gọi từ bên trong container công cụ (cùng Network Namespace với Pod -> gọi được 127.0.0.1:6060)
	// thông qua binary /tmp/probe (không cần curl/wget trong container hay sidecar).
	var headerFlags strings.Builder
	for _, h := range r.cfg.PprofHeaders {
		h = strings.TrimSpace(h)
		if h != "" {
			headerFlags.WriteString(" -fetch-header ")
			headerFlags.WriteString(quoteShellArg(h))
		}
	}

	cmd := fmt.Sprintf(
		"if [ -x /tmp/probe ]; then PBIN=/tmp/probe; elif command -v probe >/dev/null 2>&1; then PBIN=probe; else PBIN=/tmp/probe; fi; "+
			"$PBIN -fetch-url %s -fetch-b64 -fetch-timeout %d%s",
		quoteShellArg(targetURL),
		timeoutSec,
		headerFlags.String(),
	)

	cCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec+15)*time.Second)
	defer cancel()

	rawOut, err := r.k8sClient.ExecInPod(cCtx, r.cfg.K8sPod, execContainer, cmd)
	if err != nil {
		return nil, err
	}
	return decodeMarkedBase64(rawOut)
}

func fetchHTTPDirect(ctx context.Context, rawURL string, timeout time.Duration, headers []string) ([]byte, error) {
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	for _, h := range headers {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			if k != "" {
				req.Header.Add(k, v)
			}
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview := strings.TrimSpace(string(body))
		if len(preview) > 200 {
			preview = preview[:200] + "..."
		}
		return nil, fmt.Errorf("HTTP %d (%s)", resp.StatusCode, preview)
	}
	return body, nil
}

func isValidGzipBytes(data []byte) bool {
	return len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b
}

// checkPprofEndpoint kiểm tra nhanh endpoint pprof index (GET <base>/) có phản hồi 200 OK không.
func (r *Runner) checkPprofEndpoint(ctx context.Context, execContainer string) error {
	indexURL := r.pprofBaseURL() + "/"
	data, err := r.fetchPprofBytes(ctx, execContainer, indexURL, 5)
	if err != nil {
		return fmt.Errorf("không kết nối được pprof tại %s: %w", indexURL, err)
	}
	if len(data) == 0 {
		return fmt.Errorf("endpoint pprof tại %s trả về nội dung rỗng", indexURL)
	}
	return nil
}

// resolveAutoProfilers mở rộng "auto" thành danh sách profiler thực tế dựa trên kết quả nhận diện runtime.
// Quy tắc khi có "auto":
//   - Có Go pprof -> thêm "pprof"
//   - Có tiến trình Python -> thêm "pyspy"
//   - Luôn chạy "perf" bất kể ngôn ngữ nào (khi có K8sPod)
func resolveAutoProfilers(parsed []string, hasGoPprof, hasPython, hasK8sPod bool) []string {
	if !hasProfiler(parsed, "auto") {
		return parsed
	}
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p == "" || p == "auto" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	for _, p := range parsed {
		if p != "auto" {
			add(p)
			continue
		}
		if hasGoPprof {
			add("pprof")
		}
		if hasPython {
			add("pyspy")
		}
		if hasK8sPod {
			add("perf")
		}
	}
	return out
}

// detectAndResolveProfilers tự động nhận diện runtime (Go pprof / Python) trong Pod nếu PROFILE_TYPE chứa "auto".
// Khi dùng "auto", luôn đảm bảo chạy kèm "perf" bất kể ứng dụng viết bằng ngôn ngữ nào.
func (r *Runner) detectAndResolveProfilers(ctx context.Context, execContainer string) []string {
	parsed := r.parseProfilers(r.cfg.ProfileType)
	if !hasProfiler(parsed, "auto") {
		return parsed
	}

	fmt.Println("==> [Auto-Detect Profiler] Đang tự động nhận diện runtime (Go pprof / Python) trong Pod (luôn chạy kèm perf)...")
	hasGoPprof := false
	if err := r.checkPprofEndpoint(ctx, execContainer); err == nil {
		hasGoPprof = true
	}

	hasPython := false
	if r.cfg.K8sPod != "" && r.k8sClient != nil {
		pyCheckCmd := "pgrep -f 'uvicorn|gunicorn|python|fastapi|granian' | grep -v '/tmp/probe' | grep -vw \"$$\" | head -n 1"
		cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		pyOut, pyErr := r.k8sClient.ExecInPod(cCtx, r.cfg.K8sPod, execContainer, pyCheckCmd)
		cancel()
		if pyErr == nil && strings.TrimSpace(pyOut) != "" {
			if _, convErr := strconv.Atoi(strings.TrimSpace(pyOut)); convErr == nil {
				hasPython = true
			}
		}
	}

	resolved := resolveAutoProfilers(parsed, hasGoPprof, hasPython, r.cfg.K8sPod != "")
	fmt.Printf("    ✓ Kết quả nhận diện: Go pprof=%v (%s) | Python=%v | Luôn chạy perf=%v => Profilers Pha 2: [%s]\n",
		hasGoPprof, r.pprofBaseURL(), hasPython, r.cfg.K8sPod != "", strings.Join(resolved, ", "))
	if !hasGoPprof && !hasPython && r.cfg.K8sPod != "" {
		fmt.Printf("    • Lưu ý: Nếu đây là ứng dụng Go muốn thu thập thêm pprof, hãy kiểm tra pprof đang listen tại %s.\n", r.pprofBaseURL())
	}
	return resolved
}

// capturePprofHeapBaseline chụp snapshot heap trước khi phát tải Pha 2 để so sánh diff (-base) phát hiện RAM phình/leak.
func (r *Runner) capturePprofHeapBaseline(ctx context.Context, execContainer string) string {
	profiles := parsePprofProfiles(r.cfg.PprofProfiles)
	if !hasPprofProfile(profiles, "heap") {
		return ""
	}
	pprofDir := filepath.Join(r.cfg.OutDir, "pprof")
	_ = os.MkdirAll(pprofDir, 0755)

	heapURL := r.pprofBaseURL() + "/heap"
	data, err := r.fetchPprofBytes(ctx, execContainer, heapURL, 15)
	if err != nil || !isValidGzipBytes(data) {
		return ""
	}
	outPath := filepath.Join(pprofDir, "heap_before.pb.gz")
	if err := os.WriteFile(outPath, data, 0644); err != nil {
		return ""
	}
	fmt.Printf("    ✓ Đã chụp mốc Heap nền trước Pha 2: %s\n", outPath)
	return outPath
}

// collectPprofProfiles thực hiện thu thập các profile Go pprof trong lúc hệ thống chịu tải tại profRPS,
// lưu toàn bộ artifact vào <OutDir>/pprof/ và tự động sinh báo cáo phân tích (summary.txt) cho kỹ sư & AI.
func (r *Runner) collectPprofProfiles(ctx context.Context, execContainer string, profRPS float64, defaultCPUSeconds int, heapBeforePath string) *PprofResult {
	pprofDir := filepath.Join(r.cfg.OutDir, "pprof")
	_ = os.MkdirAll(pprofDir, 0755)

	res := &PprofResult{
		Dir: pprofDir,
	}

	baseURL := r.pprofBaseURL()
	profiles := parsePprofProfiles(r.cfg.PprofProfiles)
	cpuSec := r.pprofCPUSeconds(defaultCPUSeconds)
	traceSec := r.cfg.PprofTraceSeconds
	if traceSec <= 0 {
		traceSec = 5
	}

	modeDesc := "trong Pod qua /tmp/probe"
	if r.shouldFetchPprofDirect() {
		modeDesc = "HTTP trực tiếp từ Orchestrator"
	}
	fmt.Printf("\n--> [PROFILING: pprof] Đang thu thập Go pprof (%s) từ %s (%s) tại %.1f req/s...\n",
		strings.Join(profiles, ","), baseURL, modeDesc, profRPS)

	if err := r.checkPprofEndpoint(ctx, execContainer); err != nil {
		warn := fmt.Sprintf("Endpoint Go pprof không khả dụng tại %s: %v", baseURL, err)
		fmt.Printf("    [CẢNH BÁO] %s\n", warn)
		fmt.Println("    [GỢI Ý] Đảm bảo ứng dụng Go đã import `_ \"net/http/pprof\"` và listen đúng cổng PPROF_PORT (mặc định 6060).")
		res.Warnings = append(res.Warnings, warn)
		return res
	}

	collected := make(map[string]string) // profile key -> local file path
	var goroutineTextPath string

	for _, p := range profiles {
		if ctx.Err() != nil {
			break
		}
		var (
			epURL      string
			fileName   string
			timeoutSec int
			expectGzip = true
		)
		switch p {
		case "cpu":
			epURL = fmt.Sprintf("%s/profile?seconds=%d", baseURL, cpuSec)
			fileName = "cpu.pb.gz"
			timeoutSec = cpuSec + 25
			fmt.Printf("    • [pprof/cpu] Đang lấy mẫu CPU trong %ds (%s)...\n", cpuSec, epURL)
		case "heap":
			epURL = baseURL + "/heap"
			fileName = "heap.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/heap] Đang chụp snapshot Heap (inuse + allocs)...\n")
		case "allocs":
			epURL = baseURL + "/allocs"
			fileName = "allocs.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/allocs] Đang chụp snapshot Allocs...\n")
		case "goroutine":
			epURL = baseURL + "/goroutine"
			fileName = "goroutine.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/goroutine] Đang chụp snapshot Goroutines...\n")
		case "mutex":
			epURL = baseURL + "/mutex"
			fileName = "mutex.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/mutex] Đang chụp snapshot Mutex contention...\n")
		case "block":
			epURL = baseURL + "/block"
			fileName = "block.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/block] Đang chụp snapshot Block contention...\n")
		case "threadcreate":
			epURL = baseURL + "/threadcreate"
			fileName = "threadcreate.pb.gz"
			timeoutSec = 20
			fmt.Printf("    • [pprof/threadcreate] Đang chụp snapshot OS Thread creation...\n")
		case "trace":
			epURL = fmt.Sprintf("%s/trace?seconds=%d", baseURL, traceSec)
			fileName = "trace.out"
			timeoutSec = traceSec + 25
			expectGzip = false
			fmt.Printf("    • [pprof/trace] Đang thu thập Go execution trace trong %ds...\n", traceSec)
		default:
			continue
		}

		data, err := r.fetchPprofBytes(ctx, execContainer, epURL, timeoutSec)
		if err != nil {
			warn := fmt.Sprintf("Lỗi tải pprof/%s (%s): %v", p, epURL, err)
			fmt.Printf("      [CẢNH BÁO] %s\n", warn)
			res.Warnings = append(res.Warnings, warn)
			continue
		}
		if expectGzip && !isValidGzipBytes(data) {
			warn := fmt.Sprintf("Dữ liệu pprof/%s không phải định dạng gzip protobuf hợp lệ (%d bytes)", p, len(data))
			fmt.Printf("      [CẢNH BÁO] %s\n", warn)
			res.Warnings = append(res.Warnings, warn)
			continue
		}

		localPath := filepath.Join(pprofDir, fileName)
		if err := os.WriteFile(localPath, data, 0644); err != nil {
			warn := fmt.Sprintf("Không thể ghi file %s: %v", localPath, err)
			fmt.Printf("      [CẢNH BÁO] %s\n", warn)
			res.Warnings = append(res.Warnings, warn)
			continue
		}
		collected[p] = localPath
		res.Files = append(res.Files, localPath)
		fmt.Printf("      ✓ Đã lưu %s (%.1f KB)\n", localPath, float64(len(data))/1024.0)

		// Với goroutine, tải thêm bản văn bản ?debug=1 cực nhẹ để đếm tổng goroutine và cho AI đọc stack trực tiếp
		if p == "goroutine" {
			txtURL := baseURL + "/goroutine?debug=1"
			if txtData, txtErr := r.fetchPprofBytes(ctx, execContainer, txtURL, 15); txtErr == nil && len(txtData) > 0 {
				goroutineTextPath = filepath.Join(pprofDir, "goroutine.txt")
				if os.WriteFile(goroutineTextPath, txtData, 0644) == nil {
					res.Files = append(res.Files, goroutineTextPath)
					res.GoroutineCount = parseGoroutineTotal(string(txtData))
				}
			}
		}
	}

	// Tự động thử lấy /debug/vars (expvar memstats) — fail-silent nếu app không bật expvar
	if varsURL := r.pprofVarsURL(); varsURL != "" && ctx.Err() == nil {
		if varsData, err := r.fetchPprofBytes(ctx, execContainer, varsURL, 5); err == nil && len(varsData) > 0 {
			if ms := parseExpvarMemStats(varsData); ms != nil {
				res.MemStats = ms
				varsPath := filepath.Join(pprofDir, "vars.json")
				if os.WriteFile(varsPath, varsData, 0644) == nil {
					res.Files = append(res.Files, varsPath)
				}
			}
		}
	}

	if heapBeforePath != "" && fileExists(heapBeforePath) {
		res.Files = append(res.Files, heapBeforePath)
	}

	// Hậu xử lý tự động trên Machine 1 bằng `go tool pprof` để xuất summary.txt cho AI & người dùng
	analyzePprofArtifacts(ctx, res, collected, heapBeforePath, goroutineTextPath, profRPS)
	return res
}

func parseGoroutineTotal(text string) int {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "goroutine profile: total ") {
			numStr := strings.TrimSpace(strings.TrimPrefix(line, "goroutine profile: total "))
			if n, err := strconv.Atoi(numStr); err == nil {
				return n
			}
		}
	}
	return 0
}

func parseExpvarMemStats(data []byte) *PprofMemStats {
	var raw struct {
		MemStats *struct {
			Alloc         uint64  `json:"Alloc"`
			HeapInuse     uint64  `json:"HeapInuse"`
			HeapObjects   uint64  `json:"HeapObjects"`
			Sys           uint64  `json:"Sys"`
			NextGC        uint64  `json:"NextGC"`
			NumGC         uint32  `json:"NumGC"`
			PauseTotalNs  uint64  `json:"PauseTotalNs"`
			GCCPUFraction float64 `json:"GCCPUFraction"`
		} `json:"memstats"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.MemStats == nil {
		return nil
	}
	const mb = 1024.0 * 1024.0
	return &PprofMemStats{
		AllocMB:       float64(raw.MemStats.Alloc) / mb,
		HeapInuseMB:   float64(raw.MemStats.HeapInuse) / mb,
		HeapObjects:   raw.MemStats.HeapObjects,
		SysMB:         float64(raw.MemStats.Sys) / mb,
		NextGCMB:      float64(raw.MemStats.NextGC) / mb,
		NumGC:         raw.MemStats.NumGC,
		PauseTotalMs:  float64(raw.MemStats.PauseTotalNs) / 1e6,
		GCCPUFraction: raw.MemStats.GCCPUFraction,
	}
}

// analyzePprofArtifacts chạy `go tool pprof` trên Machine 1 để sinh pprof/summary.txt (đầy đủ cho AI phân tích),
// xuất SVG nếu có Graphviz `dot`, và tạo khối tóm tắt ngắn gọn để nối vào phase1-report.txt.
func analyzePprofArtifacts(ctx context.Context, res *PprofResult, collected map[string]string, heapBeforePath, goroutineTextPath string, profRPS float64) {
	hasGo := false
	if _, err := exec.LookPath("go"); err == nil {
		hasGo = true
	}
	hasDot := false
	if _, err := exec.LookPath("dot"); err == nil {
		hasDot = true
	}

	var fullBuf strings.Builder
	var shortBuf strings.Builder

	fmt.Fprintf(&fullBuf, "================================================================================\n")
	fmt.Fprintf(&fullBuf, "         BÁO CÁO PHÂN TÍCH GO PPROF PHA 2 (TẠI %.1f REQ/S)\n", profRPS)
	fmt.Fprintf(&fullBuf, "================================================================================\n")
	fmt.Fprintf(&fullBuf, "Thư mục artifact : %s\n", res.Dir)
	if res.GoroutineCount > 0 {
		fmt.Fprintf(&fullBuf, "Tổng Goroutines  : %d\n", res.GoroutineCount)
		fmt.Fprintf(&shortBuf, "  • Tổng Goroutines đang hoạt động : %d\n", res.GoroutineCount)
	}
	if res.MemStats != nil {
		ms := res.MemStats
		memLine := fmt.Sprintf("HeapAlloc=%.1fMB | HeapInuse=%.1fMB | Sys=%.1fMB | HeapObjs=%d | NumGC=%d | PauseTotal=%.1fms | GCCPU=%.2f%%",
			ms.AllocMB, ms.HeapInuseMB, ms.SysMB, ms.HeapObjects, ms.NumGC, ms.PauseTotalMs, ms.GCCPUFraction*100.0)
		fmt.Fprintf(&fullBuf, "Runtime MemStats : %s\n", memLine)
		fmt.Fprintf(&shortBuf, "  • Go Runtime MemStats (/vars)    : %s\n", memLine)
	}
	fmt.Fprintln(&fullBuf)

	if !hasGo {
		msg := "Không tìm thấy lệnh `go` trên máy điều phối để chạy `go tool pprof` tự động; các file .pb.gz gốc đã được lưu nguyên vẹn."
		fmt.Fprintf(&fullBuf, "[LƯU Ý] %s\n", msg)
		fmt.Fprintf(&shortBuf, "  • [Lưu ý] %s\n", msg)
	} else {
		// 1. CPU Profile
		if cpuPath, ok := collected["cpu"]; ok {
			out, err := runGoToolPprofTop(ctx, cpuPath, "-cum", "-nodecount=20")
			writePprofSection(&fullBuf, &shortBuf, "CPU PROFILE (Top hàm tốn CPU - cum)", out, err, 5, "")
			if hasDot {
				svgPath := filepath.Join(res.Dir, "cpu.svg")
				if err := runGoToolPprofSVG(ctx, cpuPath, svgPath); err == nil && isValidSVGFile(svgPath) {
					res.SVGs = append(res.SVGs, svgPath)
				}
			}
		}

		// 2. Heap Inuse & Heap Allocs & Heap Diff
		if heapPath, ok := collected["heap"]; ok {
			inuseOut, inuseErr := runGoToolPprofTop(ctx, heapPath, "-inuse_space", "-nodecount=20")
			writePprofSection(&fullBuf, &shortBuf, "HEAP INUSE SPACE (Bộ nhớ đang giữ trên RAM)", inuseOut, inuseErr, 5, "")

			allocOut, allocErr := runGoToolPprofTop(ctx, heapPath, "-alloc_space", "-nodecount=20")
			writePprofSection(&fullBuf, &shortBuf, "HEAP ALLOC SPACE (Áp lực cấp phát bộ nhớ / GC churn)", allocOut, allocErr, 5, "")

			if heapBeforePath != "" && fileExists(heapBeforePath) {
				diffOut, diffErr := runGoToolPprofTop(ctx, heapPath, "-inuse_space", "-base="+heapBeforePath, "-nodecount=15")
				writePprofSection(&fullBuf, &shortBuf, "HEAP INUSE DIFF (Tăng/giảm RAM trong lúc chịu tải Pha 2)", diffOut, diffErr, 5, "")
			}

			if hasDot {
				svgPath := filepath.Join(res.Dir, "heap_inuse.svg")
				if err := runGoToolPprofSVG(ctx, heapPath, svgPath, "-inuse_space"); err == nil && isValidSVGFile(svgPath) {
					res.SVGs = append(res.SVGs, svgPath)
				}
			}
		} else if allocsPath, ok := collected["allocs"]; ok {
			allocOut, allocErr := runGoToolPprofTop(ctx, allocsPath, "-alloc_space", "-nodecount=20")
			writePprofSection(&fullBuf, &shortBuf, "ALLOCS PROFILE (Áp lực cấp phát bộ nhớ)", allocOut, allocErr, 5, "")
		}

		// 3. Goroutine Profile
		if gorPath, ok := collected["goroutine"]; ok {
			gorOut, gorErr := runGoToolPprofTop(ctx, gorPath, "-nodecount=20")
			writePprofSection(&fullBuf, &shortBuf, "GOROUTINE PROFILE (Phân bổ Goroutines)", gorOut, gorErr, 5, "")
		}

		// 4. Mutex Contention
		if mutexPath, ok := collected["mutex"]; ok {
			mutOut, mutErr := runGoToolPprofTop(ctx, mutexPath, "-nodecount=15")
			writePprofSection(&fullBuf, &shortBuf, "MUTEX CONTENTION (Tranh chấp khóa sync.Mutex)", mutOut, mutErr, 5,
				"Không có mẫu mutex contention (app có thể chưa gọi runtime.SetMutexProfileFraction(5) hoặc không bị nghẽn lock).")
		}

		// 5. Block Profile
		if blockPath, ok := collected["block"]; ok {
			blkOut, blkErr := runGoToolPprofTop(ctx, blockPath, "-nodecount=15")
			writePprofSection(&fullBuf, &shortBuf, "BLOCK PROFILE (Chờ Channel / Lock / Sync)", blkOut, blkErr, 5,
				"Không có mẫu block profile (app có thể chưa gọi runtime.SetBlockProfileRate(1) hoặc không bị blocking).")
		}

		// 6. Threadcreate (nếu có yêu cầu)
		if tcPath, ok := collected["threadcreate"]; ok {
			tcOut, tcErr := runGoToolPprofTop(ctx, tcPath, "-nodecount=15")
			writePprofSection(&fullBuf, &shortBuf, "THREADCREATE PROFILE (Tạo OS Threads)", tcOut, tcErr, 5, "")
		}
	}

	// Đính kèm phần đầu goroutine.txt (?debug=1) vào summary.txt để AI thấy rõ trạng thái goroutine bị kẹt
	if goroutineTextPath != "" && fileExists(goroutineTextPath) {
		if raw, err := os.ReadFile(goroutineTextPath); err == nil && len(raw) > 0 {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			limit := 80
			if len(lines) < limit {
				limit = len(lines)
			}
			fmt.Fprintf(&fullBuf, "\n--- GOROUTINE STACKS SUMMARY (?debug=1, %d/%d dòng đầu) ---\n", limit, len(lines))
			fmt.Fprintln(&fullBuf, strings.Join(lines[:limit], "\n"))
		}
	}

	if len(res.Warnings) > 0 {
		fmt.Fprintln(&fullBuf, "\n--- CẢNH BÁO THU THẬP ---")
		for _, w := range res.Warnings {
			fmt.Fprintf(&fullBuf, "  • %s\n", w)
		}
	}

	summaryPath := filepath.Join(res.Dir, "summary.txt")
	if err := os.WriteFile(summaryPath, []byte(fullBuf.String()), 0644); err == nil {
		res.SummaryPath = summaryPath
		fmt.Printf("    ✓ Đã xuất báo cáo tổng hợp Go pprof (cho AI & kỹ sư): %s\n", summaryPath)
	}

	if res.SummaryPath != "" {
		fmt.Fprintf(&shortBuf, "  • Báo cáo chi tiết pprof (AI đọc): %s\n", res.SummaryPath)
	}
	if cpuPath, ok := collected["cpu"]; ok {
		fmt.Fprintf(&shortBuf, "  • Xem FlameGraph tương tác       : go tool pprof -http=:8081 %s\n", cpuPath)
	}
	res.SummaryBlock = shortBuf.String()
}

func runGoToolPprofTop(ctx context.Context, profilePath string, extraArgs ...string) (string, error) {
	cCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := append([]string{"tool", "pprof", "-top"}, extraArgs...)
	args = append(args, profilePath)
	cmd := exec.CommandContext(cCtx, "go", args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runGoToolPprofSVG(ctx context.Context, profilePath, outSVG string, extraArgs ...string) error {
	cCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := append([]string{"tool", "pprof", "-svg", "-output=" + outSVG}, extraArgs...)
	args = append(args, profilePath)
	cmd := exec.CommandContext(cCtx, "go", args...)
	_, err := cmd.CombinedOutput()
	return err
}

func writePprofSection(fullBuf, shortBuf *strings.Builder, title, out string, err error, topLines int, emptyHint string) {
	fmt.Fprintf(fullBuf, "--- %s ---\n", title)
	if err != nil {
		if isEmptyPprofOutput(out + " " + err.Error()) {
			hint := emptyHint
			if hint == "" {
				hint = "Không có mẫu dữ liệu (0 samples)."
			}
			fmt.Fprintf(fullBuf, "%s\n\n", hint)
			fmt.Fprintf(shortBuf, "  • %s: %s\n", title, hint)
			return
		}
		fmt.Fprintf(fullBuf, "[LỖI] %v\n%s\n\n", err, out)
		return
	}

	if isEmptyPprofOutput(out) {
		hint := emptyHint
		if hint == "" {
			hint = "Không có mẫu dữ liệu (0 samples)."
		}
		fmt.Fprintf(fullBuf, "%s\n\n", hint)
		fmt.Fprintf(shortBuf, "  • %s: %s\n", title, hint)
		return
	}

	fmt.Fprintf(fullBuf, "%s\n\n", out)

	// Rút gọn Top N dòng hàm tiêu tốn cao nhất để đưa vào phase1-report.txt
	condensed := extractPprofTopLines(out, topLines)
	if len(condensed) > 0 {
		fmt.Fprintf(shortBuf, "  • %s:\n", title)
		for _, l := range condensed {
			fmt.Fprintf(shortBuf, "      %s\n", l)
		}
	}
}

func isEmptyPprofOutput(out string) bool {
	lower := strings.ToLower(strings.TrimSpace(out))
	if lower == "" {
		return true
	}
	if strings.Contains(lower, "0 samples") ||
		strings.Contains(lower, "no samples") ||
		strings.Contains(lower, "total: 0") ||
		strings.Contains(lower, "0 of 0 total") {
		return true
	}
	// Kiểm tra nếu bảng top không có dòng hàm nào sau header "flat  flat%"
	lines := strings.Split(strings.TrimSpace(out), "\n")
	headerIdx := -1
	for i, l := range lines {
		if strings.Contains(l, "flat%") && strings.Contains(l, "cum%") {
			headerIdx = i
			break
		}
	}
	if headerIdx >= 0 && headerIdx == len(lines)-1 {
		return true
	}
	return false
}

func extractPprofTopLines(out string, maxRows int) []string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var res []string
	inTable := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Showing ") {
			res = append(res, trimmed)
			continue
		}
		if strings.Contains(trimmed, "flat%") && strings.Contains(trimmed, "cum%") {
			inTable = true
			continue
		}
		if inTable {
			res = append(res, trimmed)
			if maxRows > 0 && len(res) >= maxRows+1 { // +1 cho dòng "Showing ..."
				break
			}
		}
	}
	return res
}
