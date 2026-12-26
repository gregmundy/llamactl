package launchd

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRenderMatchesGolden(t *testing.T) {
	spec := PlistSpec{
		Label:       "com.llamactl.qwen2.5-7b-instruct",
		LlamaServer: "/opt/homebrew/bin/llama-server",
		Args: []string{
			"--model", "/Users/greg/.local/share/llama-models/qwen2.5-7b-instruct/Q4_K_M.gguf",
			"--host", "0.0.0.0",
			"--port", "8080",
		},
		LogPath:    "/Users/greg/Library/Logs/llamactl/qwen2.5-7b-instruct.log",
		WorkingDir: "/Users/greg",
	}
	got, err := Render(spec)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "sample.plist"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("Render output != golden\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestRenderEscapesXMLInArgs(t *testing.T) {
	spec := PlistSpec{
		Label:       "com.llamactl.test",
		LlamaServer: "/x/llama-server",
		Args:        []string{"--model", "/p&t<file>.gguf"},
		LogPath:     "/log",
		WorkingDir:  "/home",
	}
	got, err := Render(spec)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if bytes.Contains(got, []byte("/p&t<file>")) {
		t.Errorf("unescaped XML in output: %s", got)
	}
	if !bytes.Contains(got, []byte("/p&amp;t&lt;file&gt;")) {
		t.Errorf("expected escaped chars; got: %s", got)
	}
}

// The unified `llama serve-child` shape stores the subcommand as its own
// ProgramArguments element right after the executable; a path with
// spaces stays one element.
func TestRenderUnifiedPrefixKeepsArgvElements(t *testing.T) {
	spec := PlistSpec{
		Label:       "com.llamactl.test",
		LlamaServer: "/Users/me/My Tools/llama",
		Prefix:      []string{"serve-child"},
		Args:        []string{"--model", "/Users/me/My Models/m.gguf", "--port", "8081"},
		LogPath:     "/log",
		WorkingDir:  "/home",
	}
	got, err := Render(spec)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var doc programArgsDoc
	if err := xml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("parse rendered plist: %v", err)
	}
	want := []string{"/Users/me/My Tools/llama", "serve-child", "--model", "/Users/me/My Models/m.gguf", "--port", "8081"}
	if !reflect.DeepEqual(doc.Dict.Arrays[0].Strings, want) {
		t.Errorf("ProgramArguments = %q, want %q", doc.Dict.Arrays[0].Strings, want)
	}
}

// Legacy specs (no prefix) render byte-for-byte as before: the golden
// test above pins that; this guards against an empty element sneaking in.
func TestRenderLegacyHasNoPrefixElement(t *testing.T) {
	got, err := Render(PlistSpec{Label: "l", LlamaServer: "/x/llama-server", Args: []string{"--port", "1"}, LogPath: "/log", WorkingDir: "/h"})
	if err != nil {
		t.Fatal(err)
	}
	var doc programArgsDoc
	if err := xml.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/x/llama-server", "--port", "1"}; !reflect.DeepEqual(doc.Dict.Arrays[0].Strings, want) {
		t.Errorf("ProgramArguments = %q, want %q", doc.Dict.Arrays[0].Strings, want)
	}
}
