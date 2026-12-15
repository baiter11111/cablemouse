package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

const serviceName = "cablemouse"

// sasEventName is the event the agent sets to ask the service for
// Ctrl+Alt+Del.
const sasEventName = `Global\cablemouse-sas`

// senderConfig lives in %APPDATA%\cablemouse on the sending machine.
type senderConfig struct {
	Key    string `json:"key"`
	Server string `json:"server"`
}

// agentConfig lives in %ProgramData%\cablemouse on the receiving PC. That
// folder is readable only by SYSTEM and Administrators.
type agentConfig struct {
	Key    string `json:"key"`
	Listen string `json:"listen"`
	Allow  string `json:"allow"`
}

func senderDir() string {
	return filepath.Join(os.Getenv("APPDATA"), "cablemouse")
}

func agentDir() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "cablemouse")
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func loadSenderConfig() (*senderConfig, []byte, error) {
	var c senderConfig
	p := filepath.Join(senderDir(), "config.json")
	if err := readJSON(p, &c); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("no config at %s: run 'cablemouse keygen' first", p)
		}
		return nil, nil, err
	}
	k, err := decodeKey(c.Key)
	if err != nil {
		return nil, nil, err
	}
	return &c, k, nil
}

func loadAgentConfig() (*agentConfig, []byte, error) {
	var c agentConfig
	if err := readJSON(filepath.Join(agentDir(), "config.json"), &c); err != nil {
		return nil, nil, err
	}
	k, err := decodeKey(c.Key)
	if err != nil {
		return nil, nil, err
	}
	return &c, k, nil
}

func decodeKey(s string) ([]byte, error) {
	k, err := hex.DecodeString(s)
	if err != nil || len(k) != 32 {
		return nil, errors.New("key must be 64 hex characters (32 bytes)")
	}
	return k, nil
}

// logTo sends the standard logger to a file (kept under ~2 MB) and, when
// alsoStderr is set, to the console too.
func logTo(path string, alsoStderr bool) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if fi, err := os.Stat(path); err == nil && fi.Size() > 2<<20 {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	var w io.Writer = f
	if alsoStderr {
		w = io.MultiWriter(f, os.Stderr)
	}
	log.SetOutput(w)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
}

// tailFile returns roughly the last n lines of a file.
func tailFile(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("(%s: %v)\n", filepath.Base(path), err)
	}
	if len(b) > 64<<10 {
		b = b[len(b)-64<<10:]
	}
	lines := 0
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == '\n' {
			lines++
			if lines > n {
				return string(b[i+1:])
			}
		}
	}
	return string(b)
}
