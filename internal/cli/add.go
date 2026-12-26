package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/gregmundy/llamactl/internal/download"
	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/hf"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/safety"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newAddCmd(d *Deps) *cobra.Command {
	var quantOverride string
	var targetCtx int
	var forceFlag bool
	cmd := &cobra.Command{
		Use:   "add <input>",
		Short: "Download a preferred short-id or any HuggingFace GGUF repo",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdd(cmd.Context(), d, args[0], quantOverride, targetCtx, forceFlag)
		},
	}
	cmd.Flags().StringVar(&quantOverride, "quant", "", "override automatic quant selection")
	cmd.Flags().IntVar(&targetCtx, "ctx", 8192, "target context size for quant calculation")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "bypass the storage gate (you've been warned)")
	cmd.ValidArgsFunction = completePreferredOrModelPath()
	return cmd
}

// runAdd dispatches to runAddHFPath or runAddPreferred based on whether
// input contains a slash. force bypasses the storage gate when set.
func runAdd(ctx context.Context, d *Deps, input, quantOverride string, targetCtx int, force bool) error {
	if strings.Contains(input, "/") {
		return runAddHFPath(ctx, d, input, quantOverride, force)
	}
	return runAddPreferred(ctx, d, input, quantOverride, targetCtx, force)
}

// runAddPreferred handles the existing short-id flow unchanged.
func runAddPreferred(ctx context.Context, d *Deps, id, quantOverride string, targetCtx int, force bool) error {
	model, err := models.LookupOrSuggest(id)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	hw, err := ensureHardware(ctx, d)
	if err != nil {
		return err
	}
	var quant models.Quant
	if quantOverride != "" {
		// Explicit --quant is a user-supplied filename hint, not a
		// selector-fallback-chain pick. Don't gate it on PreferenceOrder
		// (which exists to drive QuantSelector when --quant is absent).
		// findQuantFile downstream resolves it against actual repo
		// siblings — its error message already lists what's available
		// when nothing matches, which is the correct UX. Pre-v1.5.1
		// this gate rejected community dynamic quants (Q3_K_XL, Q8_K_XL,
		// IQ3_XXS) that `fit` happily recommends.
		quant = models.Quant(quantOverride)
	} else {
		quant, err = d.QuantSelector.Select(model, hw, targetCtx)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUserError, err)
		}
	}
	repo, err := d.HFClient.RepoInfo(ctx, model.HFRepo)
	if err != nil {
		return fmt.Errorf("fetch HF repo info: %w", err)
	}
	file, expectedSHA, totalSize, err := findQuantFile(repo, quant)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	return finishAdd(ctx, d, model.ID, model.HFRepo, quant, file, expectedSHA, totalSize, model.ParamsB, model.Arch, force)
}

// runAddHFPath handles `add Org/Repo-GGUF --quant Q`. Requires explicit --quant.
func runAddHFPath(ctx context.Context, d *Deps, repoID, quantOverride string, force bool) error {
	repo, err := d.HFClient.RepoInfo(ctx, repoID)
	if err != nil {
		return fmt.Errorf("fetch HF repo info: %w", err)
	}
	if quantOverride == "" {
		available := strings.Join(availableQuantsFromSiblings(repo.Siblings), ", ")
		if available == "" {
			available = "(no .gguf siblings found)"
		}
		return fmt.Errorf("%w: add %s requires --quant; available in %s: %s",
			ErrUserError, repoID, repoID, available)
	}
	// As in runAddPreferred: pass --quant through verbatim; findQuantFile
	// is the source of truth for whether the file exists in the repo.
	quant := models.Quant(quantOverride)
	file, expectedSHA, totalSize, err := findQuantFile(repo, quant)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	id := deriveIDFromRepo(repoID)
	return finishAdd(ctx, d, id, repoID, quant, file, expectedSHA, totalSize, 0, models.Arch(""), force)
}

// deriveIDFromRepo turns "Qwen/Qwen3-8B-Instruct-GGUF" into "qwen3-8b-instruct".
// Lowercases first, then strips a trailing "-gguf" suffix (case-insensitive
// by virtue of the prior lowercase).
func deriveIDFromRepo(repoID string) string {
	base := path.Base(repoID)
	lower := strings.ToLower(base)
	return strings.TrimSuffix(lower, "-gguf")
}

// finishAdd is the convergence point for both add flows: dedupe by on-disk
// SHA, download if needed, optionally parse GGUF header (for HF-path mode
// where ParamsB/Arch are still zero), and persist metadata.
func finishAdd(ctx context.Context, d *Deps, id, repoID string, quant models.Quant,
	file, expectedSHA string, totalSize int64, paramsB float64, arch models.Arch, force bool) error {

	destDir := filepath.Join(d.SharedModelsDir, id)
	destPath := filepath.Join(destDir, string(quant)+".gguf")

	// MkdirAll destDir before the storage gate so statfs has a directory to
	// measure even when the directory does not yet exist.
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create model dir: %w", err)
	}

	headroomGiB := 1
	if d.Config != nil && d.Config.StorageHeadroomGiB > 0 {
		headroomGiB = d.Config.StorageHeadroomGiB
	}
	decision := safety.CheckAdd(d.DiskProbe, safety.AddRequest{
		Filename:      file,
		DestDir:       destDir,
		FileSize:      totalSize,
		HeadroomBytes: int64(headroomGiB) << 30,
		Force:         force,
	})
	if !decision.Allow {
		return fmt.Errorf("%w: %s\n%s", ErrUserError, decision.Reason, decision.Suggestion)
	}
	if decision.Reason != "" {
		// --force path: warn but proceed.
		fmt.Fprintln(d.Stderr, decision.Reason)
	}

	req := download.Request{
		RepoID:         repoID,
		File:           file,
		DestPath:       destPath,
		ExpectedSHA256: expectedSHA,
		TotalSize:      totalSize,
		Progress:       newProgress(d, totalSize),
	}
	if err := d.Downloader.Get(ctx, &req); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if req.WasAlreadyPresent {
		fmt.Fprintf(d.Stdout, "already present (matched SHA): %s\n", destPath)
	}

	// HF-path mode: read GGUF header to capture ParamsB/Arch.
	// Skipped for preferred-id mode (paramsB > 0 means caller already
	// supplied the values from the PreferredIDs map).
	if paramsB == 0 && arch == "" {
		header, herr := gguf.ReadHeader(destPath)
		if herr != nil {
			fmt.Fprintf(d.Stderr,
				"llamactl: warning: could not read GGUF header (%v); ParamsB/Arch omitted\n", herr)
		} else {
			paramsB = float64(header.ParamsCount) / 1e9
			arch = models.ArchFromGGUF(header.Architecture)
		}
	}

	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	meta := models.Metadata{
		ID:        id,
		Repo:      repoID,
		Quant:     quant,
		SHA256:    expectedSHA,
		GGUFPath:  destPath,
		SizeBytes: totalSize,
		AddedAt:   now(),
		ParamsB:   paramsB,
		Arch:      arch,
	}
	if err := d.ModelStore.Put(ctx, meta); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	if !req.WasAlreadyPresent {
		fmt.Fprintf(d.Stdout, "installed %s (%s, %s) -> %s\n",
			id, quant, humanFileSize(totalSize), destPath)
	}
	return nil
}

// ensureHardware reads hardware.json if present, else runs the detector and
// persists the result. Mirrors hardware.go's marshal + WriteFile pattern.
func ensureHardware(ctx context.Context, d *Deps) (hardware.Info, error) {
	data, err := os.ReadFile(d.HardwareJSONPath)
	if err == nil {
		var info hardware.Info
		if jerr := json.Unmarshal(data, &info); jerr == nil {
			return info, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return hardware.Info{}, fmt.Errorf("read hardware.json: %w", err)
	}
	info, derr := d.HardwareDetector.Detect(ctx)
	if derr != nil {
		return hardware.Info{}, fmt.Errorf("detect hardware: %w", derr)
	}
	if err := os.MkdirAll(filepath.Dir(d.HardwareJSONPath), 0o755); err != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: mkdir for hardware.json: %v\n", err)
		return info, nil
	}
	b, mErr := json.MarshalIndent(info, "", "  ")
	if mErr != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: marshal hardware.json: %v\n", mErr)
		return info, nil
	}
	if werr := os.WriteFile(d.HardwareJSONPath, b, 0o644); werr != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: persist hardware.json: %v\n", werr)
	}
	return info, nil
}

// findQuantFile looks for a sibling whose filename contains the quant
// (case-insensitive) and is a .gguf file. Rejects multi-shard (-N-of-M)
// and skips auxiliary files (mmproj, mtp-, ple-) that share a repo with
// the real model weights but aren't themselves standalone models.
//
// A backbone exported without its per-layer embedding table (no-ple-)
// isn't standalone either: it only loads with a ple- table passed via
// --ple, which add doesn't install. It is skipped in favor of a
// self-contained file of the same quant, and refused when it is the
// only match, rather than installed as a model that can't start alone.
func findQuantFile(repo hf.Repo, quant models.Quant) (file, sha string, size int64, err error) {
	qLower := strings.ToLower(string(quant))
	available := make([]string, 0, len(repo.Siblings))
	var backbones, tables []string
	for _, s := range repo.Siblings {
		if !strings.HasSuffix(strings.ToLower(s.RFilename), ".gguf") {
			continue
		}
		if isPLETable(s.RFilename) {
			tables = append(tables, s.RFilename)
		}
		if isAuxiliaryGGUF(s.RFilename) {
			continue
		}
		if needsPLECompanion(s.RFilename) {
			if strings.Contains(strings.ToLower(s.RFilename), qLower) {
				backbones = append(backbones, s.RFilename)
			}
			continue
		}
		available = append(available, s.RFilename)
		if !strings.Contains(strings.ToLower(s.RFilename), qLower) {
			continue
		}
		if strings.Contains(s.RFilename, "-of-") {
			return "", "", 0, fmt.Errorf("multi-shard GGUF (%s) not supported in v1", s.RFilename)
		}
		if s.LFS == nil || s.LFS.SHA256 == "" {
			return "", "", 0, fmt.Errorf("HF sibling %s missing lfs.sha256", s.RFilename)
		}
		return s.RFilename, s.LFS.SHA256, s.LFS.Size, nil
	}
	if len(backbones) > 0 {
		companions := "none found in the repo"
		if len(tables) > 0 {
			companions = strings.Join(tables, ", ")
		}
		return "", "", 0, fmt.Errorf("%s in %s is a backbone without its per-layer embedding table; "+
			"llama-server loads it only with a ple-*.gguf table passed via --ple (tables: %s). "+
			"llamactl add installs single-file models only; pick a self-contained quant (available: %s)",
			strings.Join(backbones, ", "), repo.ID, companions, availableOrNone(available))
	}
	return "", "", 0, fmt.Errorf("no %s file in %s; available: %s", quant, repo.ID, strings.Join(available, ", "))
}

func availableOrNone(files []string) string {
	if len(files) == 0 {
		return "none"
	}
	return strings.Join(files, ", ")
}

func humanFileSize(n int64) string {
	const u = 1024.0
	if n < int64(u) {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := u, 0
	for x := float64(n) / u; x >= u; x /= u {
		div *= u
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/div, "KMGTPE"[exp])
}

// newProgress returns a Progress configured for the current stderr. Returns
// nil when stderr is not a TTY OR when totalSize is 0 (unknown).
func newProgress(d *Deps, totalSize int64) *download.Progress {
	if totalSize <= 0 {
		return nil
	}
	f, ok := d.Stderr.(*os.File)
	isTTY := ok && term.IsTerminal(int(f.Fd()))
	if !isTTY {
		return nil
	}
	return &download.Progress{Out: d.Stderr, Total: totalSize, IsTTY: true}
}
