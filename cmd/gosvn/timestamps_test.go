package main

import (
	"os"
	"testing"
	"time"
)

func TestCommandsEndAfterFileTimes(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"f": "base\n"})
	const file = "wc/trunk/f"
	check := func(command string) {
		t.Helper()
		stat, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if age := time.Since(stat.ModTime()); age < 20*time.Millisecond {
			t.Errorf("%s ended %v after the file was written", command, age)
		}
	}
	f.write(file, "mine\n")
	runCLI(t, "revert", file)
	check("revert")
	f.write(file, "mine\n")
	runCLI(t, "ci", "-mx", "wc")
	check("ci")
	runCLI(t, "up", "-r2", "wc")
	check("up")
}
