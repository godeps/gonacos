package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestSnapshotRotationPreservesGenerationOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.json")
	for generation := 1; generation <= 5; generation++ {
		if err := rotateDumpFile(path, 3); err != nil {
			t.Fatal(err)
		}
		if err := writeDumpFile(path, []byte(strconv.Itoa(generation))); err != nil {
			t.Fatal(err)
		}
	}
	for i, suffix := range []string{"", ".1", ".2", ".3"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil || string(data) != strconv.Itoa(5-i) {
			t.Fatalf("generation %s contains %q: %v", suffix, data, err)
		}
	}
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Fatal("rotation retained more generations than configured")
	}
}

func TestSnapshotRotationFailuresPreserveCurrentDump(t *testing.T) {
	for _, tc := range []struct {
		name      string
		count     int
		directory string
	}{
		{"first backup destination", 1, ".1"},
		{"older backup source", 2, ".1"},
		{"older backup destination", 2, ".2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "snapshot.json")
			persistence, fake, _, cleanup := newTestPersistence(t, path)
			defer cleanup()
			ctx := context.Background()
			fake.setData("confirmed snapshot")
			if err := persistence.Save(ctx); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.directory == ".2" {
				if err := writeDumpFile(path+".1", before); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(path+tc.directory, 0o700); err != nil {
				t.Fatal(err)
			}
			persistence.SetBackupCount(tc.count)
			fake.setData("next snapshot")
			if err := persistence.Save(ctx); err == nil {
				t.Fatal("backup copy failure was silently ignored")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatal("failed rotation removed or changed the main dump")
			}
		})
	}
}

func TestSnapshotRotationProcessExitPreservesMainDump(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.json")
	persistence, fake, client, cleanup := newTestPersistence(t, path)
	defer cleanup()
	persistence.SetHMACKey([]byte("rotation-process-test-key"))
	ctx := context.Background()
	fake.setData("confirmed snapshot")
	if err := persistence.Save(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestSnapshotRotationProcessHelper$", "--", path)
	cmd.Env = append(os.Environ(), "GONACOS_SNAPSHOT_ROTATION_HELPER=1", "GORACE=atexit_sleep_ms=0")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("unexpected helper result: %v: %s", err, output)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatal("process exit between rotation and replacement removed the main dump")
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil || !bytes.Equal(backup, before) {
		t.Fatal("rotation did not retain an independently readable prior generation")
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	fake.setData(nil)
	if err := persistence.Load(ctx); err != nil || fake.data != "confirmed snapshot" {
		t.Fatalf("restart treated interrupted rotation as a fresh start: %v", err)
	}
}

func TestSnapshotRotationProcessHelper(t *testing.T) {
	if os.Getenv("GONACOS_SNAPSHOT_ROTATION_HELPER") != "1" {
		return
	}
	index := 0
	for index < len(os.Args) && os.Args[index] != "--" {
		index++
	}
	if index+1 >= len(os.Args) {
		os.Exit(40)
	}
	if err := rotateDumpFile(os.Args[index+1], 2); err != nil {
		os.Exit(41)
	}
	// Stop before the new main dump is written, without deferred cleanup.
	os.Exit(42)
}
