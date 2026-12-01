package cli

import (
	"reflect"
	"testing"
)

func TestMergePassthroughLoadModeReplacesRecipeCopy(t *testing.T) {
	argv := []string{"--model", "/m.gguf", "--load-mode", "mmap+mlock", "--metrics"}
	for _, spelling := range []string{"--load-mode", "-lm"} {
		got := mergePassthrough(argv, []string{spelling, "mmap"})
		want := []string{"--model", "/m.gguf", "--metrics", spelling, "mmap"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: argv = %v, want %v", spelling, got, want)
		}
	}
}
