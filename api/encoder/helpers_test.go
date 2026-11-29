package encoder

import (
	"io/ioutil"
	"path/filepath"
	"runtime"
	"testing"
)

// writeBatch writes a Windows batch file and returns its path.
func writeBatch(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := ioutil.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeSh writes a unix shell script and returns its path.
func writeSh(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := ioutil.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts require a unix host")
	}
	return path
}
