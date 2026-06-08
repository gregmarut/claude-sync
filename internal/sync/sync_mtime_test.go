package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
)

// pastTime returns a clean second-level timestamp in the past, stable across
// JSON round-trips and filesystem mtime precision.
func pastTime(secondsAgo int64) time.Time {
	return time.Unix(time.Now().Unix()-secondsAgo, 0)
}

// setMtime changes the modification time of a file under dir/name.
func setMtime(t *testing.T, dir, name string, mtime time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("Failed to set mtime on %s: %v", name, err)
	}
}

// fileMtime returns the modification time of dir/name.
func fileMtime(t *testing.T, dir, name string) time.Time {
	t.Helper()
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("Failed to stat %s: %v", name, err)
	}
	return info.ModTime()
}

// --- buildMtimeManifest ---

func TestBuildMtimeManifest_EmptyState(t *testing.T) {
	env := setupTestEnv(t)
	manifest := env.syncer.buildMtimeManifest()
	if len(manifest) != 0 {
		t.Errorf("Expected empty manifest for empty state, got %d entries", len(manifest))
	}
}

func TestBuildMtimeManifest_ReflectsStateFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# Settings")
	writeFile(t, env.claudeDir, "settings.json", "{}")
	originalMtime := pastTime(3600)
	setMtime(t, env.claudeDir, "CLAUDE.md", originalMtime)

	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	manifest := env.syncer.buildMtimeManifest()
	if len(manifest) != 2 {
		t.Fatalf("Expected 2 entries in manifest, got %d", len(manifest))
	}

	got, ok := manifest["CLAUDE.md"]
	if !ok {
		t.Fatal("Expected CLAUDE.md in manifest")
	}
	if !got.Equal(originalMtime) {
		t.Errorf("Manifest mtime mismatch: got %v, want %v", got, originalMtime)
	}
}

// --- uploadMtimeManifest / downloadMtimeManifest round-trip ---

func TestMtimeManifestRoundTrip(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	//inject known mtime directly into state
	knownMtime := pastTime(7200)
	env.syncer.state.mu.Lock()
	env.syncer.state.Files["projects/abc/session.jsonl"] = &FileState{
		Path:    "projects/abc/session.jsonl",
		Hash:    "fakehash",
		ModTime: knownMtime,
	}
	env.syncer.state.mu.Unlock()

	if err := env.syncer.uploadMtimeManifest(ctx); err != nil {
		t.Fatalf("uploadMtimeManifest failed: %v", err)
	}

	got := env.syncer.downloadMtimeManifest(ctx)
	if got == nil {
		t.Fatal("downloadMtimeManifest returned nil")
	}
	mtime, ok := got["projects/abc/session.jsonl"]
	if !ok {
		t.Fatal("Expected projects/abc/session.jsonl in downloaded manifest")
	}
	if !mtime.Equal(knownMtime) {
		t.Errorf("Mtime mismatch: got %v, want %v", mtime, knownMtime)
	}
}

func TestDownloadMtimeManifest_MissingKey(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	//no manifest has been uploaded — should return nil gracefully
	got := env.syncer.downloadMtimeManifest(ctx)
	if got != nil {
		t.Errorf("Expected nil for missing manifest, got %v", got)
	}
}

// --- push uploads the manifest ---

func TestPushUploadsManifest(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	writeFile(t, env.claudeDir, "CLAUDE.md", "# Settings")

	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	//manifest key must exist in remote storage
	_, err := env.store.Download(ctx, mtimeManifestKey)
	if err != nil {
		t.Errorf("Expected manifest at %s, got error: %v", mtimeManifestKey, err)
	}
}

// --- pull restores original modification times ---

func TestPullRestoresOriginalMtimes(t *testing.T) {
	ctx := context.Background()

	//device A: create file with a known mtime set in the past
	envA := setupTestEnv(t)
	writeFile(t, envA.claudeDir, "CLAUDE.md", "# My Settings")
	originalMtime := pastTime(3600) // 1 hour ago
	setMtime(t, envA.claudeDir, "CLAUDE.md", originalMtime)

	if _, err := envA.syncer.Push(ctx); err != nil {
		t.Fatalf("Device A push failed: %v", err)
	}

	//device B: fresh machine sharing the same storage and encryptor
	tmpB := t.TempDir()
	claudeDirB := filepath.Join(tmpB, ".claude")
	stateDirB := filepath.Join(tmpB, ".claude-sync")
	if err := os.MkdirAll(claudeDirB, 0755); err != nil {
		t.Fatalf("Failed to create claudeDirB: %v", err)
	}
	if err := os.MkdirAll(stateDirB, 0700); err != nil {
		t.Fatalf("Failed to create stateDirB: %v", err)
	}
	stateB, err := LoadStateFromDir(stateDirB)
	if err != nil {
		t.Fatalf("Failed to load stateB: %v", err)
	}
	syncerB := &Syncer{
		storage:   envA.store,
		encryptor: envA.syncer.encryptor,
		state:     stateB,
		claudeDir: claudeDirB,
		quiet:     true,
		cfg:       &config.Config{},
	}

	if _, err := syncerB.Pull(ctx); err != nil {
		t.Fatalf("Device B pull failed: %v", err)
	}

	//the file's mtime on device B must equal the original mtime from device A
	got := fileMtime(t, claudeDirB, "CLAUDE.md")
	if !got.Equal(originalMtime) {
		t.Errorf("Mtime not preserved: got %v, want %v", got, originalMtime)
	}
}

func TestPullRestoresMtimes_MultipleFiles(t *testing.T) {
	ctx := context.Background()

	envA := setupTestEnv(t)
	writeFile(t, envA.claudeDir, "CLAUDE.md", "# Settings")
	writeFile(t, envA.claudeDir, "settings.json", "{}")
	writeFile(t, envA.claudeDir, "agents/helper.json", `{"name":"helper"}`)

	oldMtime := pastTime(86400) // 1 day ago
	recentMtime := pastTime(300) // 5 minutes ago
	setMtime(t, envA.claudeDir, "CLAUDE.md", oldMtime)
	setMtime(t, envA.claudeDir, "settings.json", recentMtime)
	//agents/helper.json left with its natural mtime

	if _, err := envA.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	tmpB := t.TempDir()
	claudeDirB := filepath.Join(tmpB, ".claude")
	stateDirB := filepath.Join(tmpB, ".claude-sync")
	os.MkdirAll(claudeDirB, 0755)
	os.MkdirAll(stateDirB, 0700)
	stateB, _ := LoadStateFromDir(stateDirB)
	syncerB := &Syncer{
		storage:   envA.store,
		encryptor: envA.syncer.encryptor,
		state:     stateB,
		claudeDir: claudeDirB,
		quiet:     true,
		cfg:       &config.Config{},
	}

	if _, err := syncerB.Pull(ctx); err != nil {
		t.Fatalf("Pull failed: %v", err)
	}

	if got := fileMtime(t, claudeDirB, "CLAUDE.md"); !got.Equal(oldMtime) {
		t.Errorf("CLAUDE.md mtime: got %v, want %v", got, oldMtime)
	}
	if got := fileMtime(t, claudeDirB, "settings.json"); !got.Equal(recentMtime) {
		t.Errorf("settings.json mtime: got %v, want %v", got, recentMtime)
	}
}

// --- pull without a manifest does not error ---

func TestPullWithoutManifest_Succeeds(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	//manually upload a file without uploading a manifest
	content := []byte("# Direct upload")
	encrypted, err := env.syncer.encryptor.Encrypt(content)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}
	if err := env.store.Upload(ctx, "CLAUDE.md.age", encrypted); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	//pull should succeed and download the file even with no manifest
	result, err := env.syncer.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if len(result.Downloaded) != 1 {
		t.Errorf("Expected 1 download, got %d", len(result.Downloaded))
	}
}

// --- _meta/ files are not downloaded as regular files ---

func TestPullExcludesMetaFiles(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	//write a regular file and push (which also uploads the manifest)
	writeFile(t, env.claudeDir, "CLAUDE.md", "# Settings")
	if _, err := env.syncer.Push(ctx); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	//now create a second syncer on a fresh dir and pull
	tmpB := t.TempDir()
	claudeDirB := filepath.Join(tmpB, ".claude")
	stateDirB := filepath.Join(tmpB, ".claude-sync")
	os.MkdirAll(claudeDirB, 0755)
	os.MkdirAll(stateDirB, 0700)
	stateB, _ := LoadStateFromDir(stateDirB)
	syncerB := &Syncer{
		storage:   env.store,
		encryptor: env.syncer.encryptor,
		state:     stateB,
		claudeDir: claudeDirB,
		quiet:     true,
		cfg:       &config.Config{},
	}

	result, err := syncerB.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}

	//only the user file should be downloaded — the manifest must not appear
	for _, path := range result.Downloaded {
		if strings.HasPrefix(path, "_meta/") {
			t.Errorf("Pull downloaded a _meta/ file that should be excluded: %s", path)
		}
	}

	//_meta/ directory must not exist in the claude dir
	if _, err := os.Stat(filepath.Join(claudeDirB, "_meta")); !os.IsNotExist(err) {
		t.Error("Expected _meta/ directory to not exist in claude dir after pull")
	}
}
