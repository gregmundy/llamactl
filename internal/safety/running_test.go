package safety

import (
	"context"
	"errors"
	"testing"

	"github.com/gregmundy/llamactl/internal/launchd"
)

type fakeLister struct {
	out []launchd.RunningService
	err error
}

func (f fakeLister) ListRunningServices(dir string) ([]launchd.RunningService, error) {
	return f.out, f.err
}

type fakeResolver struct {
	infoByLabel map[string]launchd.ServiceInfo
	errByLabel  map[string]error
}

func (f fakeResolver) Print(ctx context.Context, label string) (launchd.ServiceInfo, error) {
	if err, ok := f.errByLabel[label]; ok {
		return launchd.ServiceInfo{}, err
	}
	return f.infoByLabel[label], nil
}

type fakeInspector struct {
	rssByPID map[int]int64
	errByPID map[int]error
}

func (f fakeInspector) RSS(pid int) (int64, error) {
	if err, ok := f.errByPID[pid]; ok {
		return 0, err
	}
	return f.rssByPID[pid], nil
}

func TestLaunchdProbe_List_HappyPath(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "gemma-4", Port: 8082},
			{ID: "qwen3-1.7b", Port: 8083},
		}},
		Resolver: fakeResolver{
			infoByLabel: map[string]launchd.ServiceInfo{
				"com.llamactl.gemma-4":    {PID: 100},
				"com.llamactl.qwen3-1.7b": {PID: 200},
			},
		},
		Inspector: fakeInspector{rssByPID: map[int]int64{
			100: 5_000_000_000,
			200: 2_200_000_000,
		}},
		PlistDir: "/fake",
	}

	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d runs, want 2", len(got))
	}
	if got[0].ID != "gemma-4" || got[0].PID != 100 || got[0].RSS != 5_000_000_000 {
		t.Errorf("Run[0] = %+v, want gemma-4/100/5GB", got[0])
	}
	if got[1].ID != "qwen3-1.7b" || got[1].PID != 200 || got[1].RSS != 2_200_000_000 {
		t.Errorf("Run[1] = %+v, want qwen3-1.7b/200/2.2GB", got[1])
	}
}

func TestLaunchdProbe_List_ListerError(t *testing.T) {
	probe := &LaunchdProbe{
		Lister:    fakeLister{err: errors.New("boom")},
		Resolver:  fakeResolver{},
		Inspector: fakeInspector{},
	}
	_, err := probe.List(context.Background())
	if err == nil {
		t.Fatal("expected error from List, got nil")
	}
}

func TestLaunchdProbe_List_PIDResolverErrorSkipsEntry(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "good", Port: 8082},
			{ID: "bad", Port: 8083},
		}},
		Resolver: fakeResolver{
			infoByLabel: map[string]launchd.ServiceInfo{
				"com.llamactl.good": {PID: 100},
			},
			errByLabel: map[string]error{
				"com.llamactl.bad": errors.New("launchctl failed"),
			},
		},
		Inspector: fakeInspector{rssByPID: map[int]int64{100: 5_000_000_000}},
	}
	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d runs, want 1 (bad resolver entry skipped)", len(got))
	}
	if got[0].ID != "good" {
		t.Errorf("kept %q, want good", got[0].ID)
	}
}

func TestLaunchdProbe_List_RSSErrorSkipsEntry(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "good", Port: 8082},
			{ID: "bad", Port: 8083},
		}},
		Resolver: fakeResolver{
			infoByLabel: map[string]launchd.ServiceInfo{
				"com.llamactl.good": {PID: 100},
				"com.llamactl.bad":  {PID: 200},
			},
		},
		Inspector: fakeInspector{
			rssByPID: map[int]int64{100: 5_000_000_000},
			errByPID: map[int]error{200: errors.New("ps failed")},
		},
	}
	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d runs, want 1 (bad PID skipped)", len(got))
	}
	if got[0].ID != "good" {
		t.Errorf("kept %q, want good", got[0].ID)
	}
}

func TestLaunchdProbe_List_ZeroPIDSkipped(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "loaded-not-running", Port: 8082},
			{ID: "running", Port: 8083},
		}},
		Resolver: fakeResolver{
			infoByLabel: map[string]launchd.ServiceInfo{
				"com.llamactl.loaded-not-running": {PID: 0}, // loaded but stopped
				"com.llamactl.running":            {PID: 42},
			},
		},
		Inspector: fakeInspector{rssByPID: map[int]int64{42: 3_000_000_000}},
	}
	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d runs, want 1 (zero-PID skipped)", len(got))
	}
	if got[0].ID != "running" {
		t.Errorf("kept %q, want running", got[0].ID)
	}
}
