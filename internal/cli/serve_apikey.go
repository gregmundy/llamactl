package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gregmundy/llamactl/internal/server"
)

// serverAPIKeyFile is the file, next to config.yaml, that holds the API key
// for llama-server's --api-key-file.
const serverAPIKeyFile = "server-api-key"

// apiKeyArgs returns the server arguments that set the API key. When the
// server accepts --api-key-file, the key goes in a 0600 file next to the
// config so it never appears in `ps` output or the LaunchAgent plist. Older
// builds, and keys that can't be one line of that file (a line break, or a
// leading '#' that llama-server reads as a comment), keep --api-key.
func apiKeyArgs(d *Deps, caps server.Capabilities, key string) ([]string, error) {
	if !caps.APIKeyFile || d.ConfigPath == "" || strings.ContainsAny(key, "\r\n") || strings.HasPrefix(key, "#") {
		return []string{"--api-key", key}, nil
	}
	path := filepath.Join(filepath.Dir(d.ConfigPath), serverAPIKeyFile)
	if err := writePrivateFile(path, []byte(key+"\n")); err != nil {
		return nil, fmt.Errorf("write API key file: %w", err)
	}
	return []string{"--api-key-file", path}, nil
}

// writePrivateFile replaces path with data, readable only by the owner. The
// temporary file is created 0600, so the key is never briefly world-readable.
func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
