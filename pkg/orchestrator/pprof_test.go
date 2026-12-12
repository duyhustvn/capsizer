package orchestrator

import (
	"context"
	"encoding/base64"
	"expvar"
	"net/http"
	"net/http/httptest"
	"net/http/pprof"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePprofProfiles(t *testing.T) {
	got := parsePprofProfiles("block, trace, mem, profile, goroutines, heap, mutex")
	want := []string{"cpu", "block", "heap", "goroutine", "mutex", "trace"}
	if len(got) != len(want) {
		t.Fatalf("parsePprofProfiles len=%d (%v); want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("parsePprofProfiles[%d] = %q; want %q (full=%v)", i, got[i], want[i], got)
		}
	}

	def := parsePprofProfiles("")
	wantDef := []string{"cpu", "heap", "goroutine", "mutex", "block"}
	if strings.Join(def, ",") != strings.Join(wantDef, ",") {
		t.Errorf("default profiles = %v; want %v", def, wantDef)
	}
}

func TestDecodeMarkedBase64(t *testing.T) {
	orig := []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02, 0x03, 0x04}
	encoded := base64.StdEncoding.EncodeToString(orig)
	noisy := "Warning: Permanently added host\nCAPSIZER_B64_BEGIN\n" + encoded[:4] + "\n" + encoded[4:] + "\nCAPSIZER_B64_END\ntrailing noise"

	got, err := decodeMarkedBase64(noisy)
	if err != nil {
		t.Fatalf("decodeMarkedBase64 failed: %v", err)
	}
	if string(got) != string(orig) {
		t.Errorf("decoded bytes = %x; want %x", got, orig)
	}
}

func TestConfig_PprofAndHealthPathFromEnv(t *testing.T) {
	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, "scenario.env")
	content := `
PROFILE_TYPE="pprof,perf"
HEALTH_PATH="/healthz"
PPROF_PORT="6061"
PPROF_PATH="/internal/debug/pprof/"
PPROF_PROFILES="cpu,heap,goroutine,trace"
PPROF_SECONDS="20"
PPROF_TRACE_SECONDS="4"
PPROF_HEADERS="Authorization: Bearer tok123; X-Env: staging"
`
	if err := os.WriteFile(envPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := NewDefaultConfig()
	cfg.ApplyScenarioEnv(envPath)
	cfg.Finalize()

	if cfg.ProfileType != "pprof,perf" {
		t.Errorf("ProfileType = %q; want 'pprof,perf'", cfg.ProfileType)
	}
	if cfg.HealthPath != "/healthz" {
		t.Errorf("HealthPath = %q; want '/healthz'", cfg.HealthPath)
	}
	if cfg.PprofPort != 6061 {
		t.Errorf("PprofPort = %d; want 6061", cfg.PprofPort)
	}
	if cfg.PprofPath != "/internal/debug/pprof" {
		t.Errorf("PprofPath = %q; want '/internal/debug/pprof'", cfg.PprofPath)
	}
	if cfg.PprofProfiles != "cpu,heap,goroutine,trace" {
		t.Errorf("PprofProfiles = %q; want 'cpu,heap,goroutine,trace'", cfg.PprofProfiles)
	}
	if cfg.PprofSeconds != 20 {
		t.Errorf("PprofSeconds = %d; want 20", cfg.PprofSeconds)
	}
	if cfg.PprofTraceSeconds != 4 {
		t.Errorf("PprofTraceSeconds = %d; want 4", cfg.PprofTraceSeconds)
	}
	if len(cfg.PprofHeaders) != 2 || cfg.PprofHeaders[0] != "Authorization: Bearer tok123" || cfg.PprofHeaders[1] != "X-Env: staging" {
		t.Errorf("PprofHeaders = %v; want 2 headers", cfg.PprofHeaders)
	}
}

func TestParseProfilersAndDuration(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.PprofProfiles = "cpu,heap,goroutine,trace"
	cfg.PprofSeconds = 15
	cfg.PprofTraceSeconds = 4
	r := &Runner{cfg: cfg}

	profs := r.parseProfilers("go-pprof, perf, pprof")
	if strings.Join(profs, ",") != "pprof,perf" {
		t.Errorf("parseProfilers = %v; want [pprof perf]", profs)
	}

	// pprof = 8 + (15+4) + (4+4) = 35; perf = 30+5 = 35; warmup(5)+5 = 10 -> total 80
	dur := r.estimatePhase2Duration(profs, 30, 5)
	if dur != 80 {
		t.Errorf("estimatePhase2Duration = %d; want 80", dur)
	}

	// Đảm bảo "all" vẫn tương thích ngược là pyspy,perf
	allProfs := r.parseProfilers("all")
	if strings.Join(allProfs, ",") != "pyspy,perf" {
		t.Errorf("parseProfilers('all') = %v; want [pyspy perf]", allProfs)
	}

	// Đảm bảo mặc định NewDefaultConfig là "auto"
	if NewDefaultConfig().ProfileType != "auto" {
		t.Errorf("default ProfileType = %q; want 'auto'", NewDefaultConfig().ProfileType)
	}
}

func TestResolveAutoProfilers_AlwaysIncludesPerfInK8s(t *testing.T) {
	cases := []struct {
		name       string
		parsed     []string
		hasGoPprof bool
		hasPython  bool
		hasK8sPod  bool
		want       string
	}{
		{
			name:       "Go app with pprof in K8s",
			parsed:     []string{"auto"},
			hasGoPprof: true,
			hasPython:  false,
			hasK8sPod:  true,
			want:       "pprof,perf",
		},
		{
			name:       "Python app in K8s",
			parsed:     []string{"auto"},
			hasGoPprof: false,
			hasPython:  true,
			hasK8sPod:  true,
			want:       "pyspy,perf",
		},
		{
			name:       "Both Go and Python in same Pod",
			parsed:     []string{"auto"},
			hasGoPprof: true,
			hasPython:  true,
			hasK8sPod:  true,
			want:       "pprof,pyspy,perf",
		},
		{
			name:       "Other language or Go without pprof in K8s",
			parsed:     []string{"auto"},
			hasGoPprof: false,
			hasPython:  false,
			hasK8sPod:  true,
			want:       "perf",
		},
		{
			name:       "Go app outside K8s with direct PprofURL",
			parsed:     []string{"auto"},
			hasGoPprof: true,
			hasPython:  false,
			hasK8sPod:  false,
			want:       "pprof",
		},
		{
			name:       "Explicit pprof only is respected",
			parsed:     []string{"pprof"},
			hasGoPprof: true,
			hasPython:  true,
			hasK8sPod:  true,
			want:       "pprof",
		},
	}

	for _, tc := range cases {
		got := resolveAutoProfilers(tc.parsed, tc.hasGoPprof, tc.hasPython, tc.hasK8sPod)
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: got %v; want [%s]", tc.name, got, tc.want)
		}
	}
}

func TestCollectPprofProfiles_EndToEndLiveServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/debug/vars", expvar.Handler())

	srv := httptest.NewServer(mux)
	defer srv.Close()

	outDir := t.TempDir()
	cfg := NewDefaultConfig()
	cfg.OutDir = outDir
	cfg.ProfileType = "pprof"
	cfg.PprofURL = srv.URL + "/debug/pprof"
	cfg.PprofProfiles = "cpu,heap,goroutine,mutex,block"
	cfg.PprofSeconds = 1
	cfg.Finalize()

	r := &Runner{cfg: cfg}
	ctx := context.Background()

	// Kiểm tra preflight check endpoint
	if err := r.checkPprofEndpoint(ctx, ""); err != nil {
		t.Fatalf("checkPprofEndpoint failed: %v", err)
	}

	// Chụp mốc heap nền trước Pha 2
	heapBefore := r.capturePprofHeapBaseline(ctx, "")
	if heapBefore == "" || !fileExists(heapBefore) {
		t.Fatalf("expected heap_before.pb.gz to be captured")
	}

	// Cấp phát nhẹ và tạo công việc CPU trong 1s để profile có dữ liệu thực
	sink := make([][]byte, 0, 16)
	for i := 0; i < 16; i++ {
		buf := make([]byte, 32*1024)
		buf[0] = byte(i)
		sink = append(sink, buf)
	}
	_ = sink

	res := r.collectPprofProfiles(ctx, "", 16.0, 1, heapBefore)
	if res == nil {
		t.Fatal("collectPprofProfiles returned nil")
	}

	expectedFiles := []string{
		"cpu.pb.gz",
		"heap_before.pb.gz",
		"heap.pb.gz",
		"goroutine.pb.gz",
		"goroutine.txt",
		"mutex.pb.gz",
		"block.pb.gz",
		"vars.json",
		"summary.txt",
	}
	for _, f := range expectedFiles {
		full := filepath.Join(outDir, "pprof", f)
		if !fileExists(full) {
			t.Errorf("expected artifact missing: %s (warnings: %v)", full, res.Warnings)
		}
	}

	if res.GoroutineCount <= 0 {
		t.Errorf("GoroutineCount = %d; want > 0", res.GoroutineCount)
	}
	if res.MemStats == nil {
		t.Errorf("expected MemStats to be parsed from /debug/vars")
	}
	if res.SummaryPath == "" {
		t.Fatalf("SummaryPath is empty")
	}

	summaryBytes, err := os.ReadFile(res.SummaryPath)
	if err != nil {
		t.Fatalf("failed to read summary.txt: %v", err)
	}
	summaryText := string(summaryBytes)
	for _, mustHave := range []string{
		"BÁO CÁO PHÂN TÍCH GO PPROF PHA 2",
		"HEAP INUSE SPACE",
		"HEAP ALLOC SPACE",
		"HEAP INUSE DIFF",
		"GOROUTINE PROFILE",
		"GOROUTINE STACKS SUMMARY",
		"Runtime MemStats",
	} {
		if !strings.Contains(summaryText, mustHave) {
			t.Errorf("summary.txt missing expected section %q", mustHave)
		}
	}
	if strings.TrimSpace(res.SummaryBlock) == "" {
		t.Errorf("SummaryBlock is empty")
	}
}
