package safety

import (
	"context"

	"github.com/gregmundy/llamactl/internal/launchd"
)

// Run is one currently-loaded llama-server (launchd label
// com.llamactl.<id>) with its kernel-reported RSS at probe time.
type Run struct {
	ID  string
	PID int
	RSS int64 // bytes
}

// RunningSetProbe enumerates current llamactl-managed serves.
type RunningSetProbe interface {
	List(ctx context.Context) ([]Run, error)
}

// LaunchdLister is the seam over launchd.ListRunningServices.
// Local interface (Go structural typing) keeps the dep narrow.
type LaunchdLister interface {
	ListRunningServices(dir string) ([]launchd.RunningService, error)
}

// PIDResolver resolves the live PID for a launchd service label.
// Wraps launchctl print; returns zero PID when the service is loaded
// but not running.
type PIDResolver interface {
	Print(ctx context.Context, label string) (launchd.ServiceInfo, error)
}

// ProcInspector is the seam over proc.Inspector.RSS.
type ProcInspector interface {
	RSS(pid int) (int64, error)
}

// LaunchdProbe is the production adapter. PlistDir is typically
// ~/Library/LaunchAgents; Lister, Resolver, and Inspector are real
// adapters in production and fakes in tests.
type LaunchdProbe struct {
	Lister    LaunchdLister
	Resolver  PIDResolver
	Inspector ProcInspector
	PlistDir  string
}

// LaunchdAdapter is the production adapter for LaunchdLister.
// Wraps the package-level launchd.ListRunningServices function.
// Zero-value usable.
type LaunchdAdapter struct{}

func (LaunchdAdapter) ListRunningServices(dir string) ([]launchd.RunningService, error) {
	return launchd.ListRunningServices(dir)
}

// List enumerates running llamactl serves and samples each RSS.
// A lister-level error is returned to the caller. Per-entry errors
// (PID resolution failure, zero PID for a stopped-but-loaded service,
// RSS lookup failure) are silently skipped — better to undercount than
// to refuse the gate over a transient error.
func (p *LaunchdProbe) List(ctx context.Context) ([]Run, error) {
	services, err := p.Lister.ListRunningServices(p.PlistDir)
	if err != nil {
		return nil, err
	}
	runs := make([]Run, 0, len(services))
	for _, svc := range services {
		label := "com.llamactl." + svc.ID
		info, err := p.Resolver.Print(ctx, label)
		if err != nil || info.PID <= 0 {
			continue
		}
		rss, err := p.Inspector.RSS(info.PID)
		if err != nil {
			continue
		}
		runs = append(runs, Run{ID: svc.ID, PID: info.PID, RSS: rss})
	}
	return runs, nil
}
