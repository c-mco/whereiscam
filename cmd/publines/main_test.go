package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.txt")
	bad := filepath.Join(dir, "bad.txt")
	os.WriteFile(good, []byte("One.\nTwo.\nThree.\n[work]\nAt work.\n"), 0o644)
	os.WriteFile(bad, []byte("One.\n[xmas]\nHo.\n"), 0o644)

	var out, errOut bytes.Buffer
	if code := run([]string{"check", good}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "3 general, 1 work") {
		t.Fatalf("good file: code %d, out %q, err %q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", bad}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "unknown section [xmas]") {
		t.Fatalf("bad file: code %d, err %q", code, errOut.String())
	}
	if code := run([]string{"check"}, &out, &errOut); code != 2 {
		t.Fatalf("no file: code %d", code)
	}
}

func TestDefaultsPassCheck(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"defaults"}, &out, &errOut); code != 0 {
		t.Fatalf("defaults: code %d", code)
	}
	path := filepath.Join(t.TempDir(), "defaults.txt")
	os.WriteFile(path, out.Bytes(), 0o644)
	if code := run([]string{"check", path}, &out, &errOut); code != 0 {
		t.Fatalf("defaults fail check: %s", errOut.String())
	}
}
