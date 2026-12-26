package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"text/tabwriter"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/spf13/cobra"
)

func newListCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List installed models",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runList(cmd.Context(), d)
		},
	}
}

func runList(ctx context.Context, d *Deps) error {
	entries, err := d.ModelStore.List(ctx)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(d.Stdout, "no models installed")
		return nil
	}
	tw := tabwriter.NewWriter(d.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL-ID\tQUANT\tPARAMS\tSIZE\tPATH\tADDED\tLAST-SERVED")
	for i, m := range entries {
		// Self-heal: cheap path. Normalize legacy Arch strings written by
		// older llamactl versions (e.g. "qwen2.5" before v1.4.0, "mistral"
		// before v1.4.1). No GGUF re-parse needed — purely a string
		// substitution against a known-rename table.
		if norm := models.NormalizeArch(m.Arch); norm != m.Arch {
			m.Arch = norm
			_ = d.ModelStore.Put(ctx, m)
			entries[i] = m
		}

		// Self-heal: if metadata has no ParamsB but the GGUF file exists,
		// re-parse the header and write back any values that were missing.
		// Gemma 4 entries are re-derived too: before tensor-sum counting they
		// stored a dense estimate that ignored MoE experts (26B-A4B as 4.6 B).
		if (m.ParamsB == 0 || m.Arch == models.ArchGemma4) && m.GGUFPath != "" {
			if _, statErr := os.Stat(m.GGUFPath); statErr == nil {
				if h, perr := gguf.ReadHeaderWithTensors(m.GGUFPath); perr == nil {
					changed := false
					if p := float64(h.ParamsCount) / 1e9; p > 0 && math.Abs(p-m.ParamsB) > 0.01*p {
						m.ParamsB = p
						changed = true
					}
					if m.Arch == "" && h.Architecture != "" {
						if a := models.ArchFromGGUF(h.Architecture); a != "" {
							m.Arch = a
							changed = true
						}
					}
					if changed {
						_ = d.ModelStore.Put(ctx, m)
						entries[i] = m
					}
				}
			}
		}
		size := humanFileSize(m.SizeBytes)
		fi, statErr := d.FS.Stat(m.GGUFPath)
		switch {
		case statErr == nil:
			size = humanFileSize(fi.Size())
		case errors.Is(statErr, fs.ErrNotExist):
			size = "(missing)"
		default:
			size = "(stat err)"
		}
		params := "?"
		if m.ParamsB > 0 {
			params = formatParamsB(m.ParamsB)
		}
		lastServed := ""
		if !m.LastServedAt.IsZero() {
			lastServed = m.LastServedAt.Format("2006-01-02")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.ID, m.Quant, params, size, m.GGUFPath, m.AddedAt.Format("2006-01-02"), lastServed)
	}
	return tw.Flush()
}

// formatParamsB shows at most one decimal ("7.6 B", "12 B", "0.6 B"); raw
// estimates like 4.640407552 are noise at that precision.
func formatParamsB(b float64) string {
	r := math.Round(b*10) / 10
	if r == 0 {
		return fmt.Sprintf("%.2g B", b)
	}
	return strconv.FormatFloat(r, 'f', -1, 64) + " B"
}
