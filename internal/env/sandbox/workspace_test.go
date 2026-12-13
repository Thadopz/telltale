package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testWorkspace(t *testing.T, runID string, options Options) *Workspace {
	t.Helper()
	ws, err := Open(runID, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ws.Cleanup(); err != nil {
			t.Error(err)
		}
	})
	return ws
}

func writeArtifact(t *testing.T, ws *Workspace, content string) Entry {
	t.Helper()
	entry, err := ws.Materialize(Artifact{
		EvidenceID: "ev_report",
		Kind:       "logs",
		Content:    strings.NewReader(content),
		Truncated:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestWorkspaceIsolationAndReadOnlyFiles(t *testing.T) {
	root := t.TempDir()
	options := Options{Root: root}
	first := testWorkspace(t, "run-first", options)
	second := testWorkspace(t, "run-second", options)
	entry := writeArtifact(t, first, "scoped observation")
	if _, err := Open("run-first", options); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate workspace was accepted: %v", err)
	}
	if _, err := second.Read(entry.RelativePath, 500); err == nil {
		t.Fatal("another run could read an artifact")
	}
	if _, err := first.Read(entry.RelativePath, entry.SizeBytes-1); err == nil {
		t.Fatal("read limit was ignored")
	}
	content, err := first.Read(entry.RelativePath, entry.SizeBytes)
	if err != nil || string(content) != "scoped observation" {
		t.Fatalf("unexpected artifact read: %q, %v", content, err)
	}
	sum := sha256.Sum256(content)
	if entry.SHA256 != hex.EncodeToString(sum[:]) || !entry.Truncated ||
		entry.EvidenceID != "ev_report" || entry.Kind != "logs" || entry.CreatedAt.IsZero() {
		t.Fatalf("incomplete artifact metadata: %+v", entry)
	}
	path := filepath.Join(root, first.RunID(), filepath.FromSlash(entry.RelativePath))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0222 != 0 {
		t.Fatalf("artifact has write permission: %v", info.Mode())
	}
	manifest := first.List()
	manifest.Artifacts[0].SHA256 = "changed externally"
	if first.List().Artifacts[0] != entry {
		t.Fatal("caller modified the sandbox manifest")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, len(content)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Read(entry.RelativePath, entry.SizeBytes); err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("same-size content tampering was accepted: %v", err)
	}
}

func TestWorkspaceRejectsTraversalAndUnregisteredPaths(t *testing.T) {
	root := t.TempDir()
	options := Options{Root: root}
	for _, id := range []string{"../other", "..", "/absolute", `C:\absolute`, "run/other"} {
		if _, err := Open(id, options); err == nil {
			t.Fatalf("accepted run ID %q", id)
		}
	}
	ws := testWorkspace(t, "run-paths", options)
	entry := writeArtifact(t, ws, "bounded logs")
	for _, path := range []string{
		"../manifest.json",
		"artifacts/../manifest.json",
		"artifacts/./" + entry.ArtifactID,
		filepath.Join(root, "run-paths", filepath.FromSlash(entry.RelativePath)),
		`artifacts\` + entry.ArtifactID,
		entry.RelativePath + ":alternate",
		"artifacts/art-00000000000000000000000000000000",
	} {
		if _, err := ws.Read(path, 500); err == nil {
			t.Fatalf("accepted path %q", path)
		}
	}
}

func TestWorkspaceRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	ws := testWorkspace(t, "run-link", Options{Root: root})
	entry := writeArtifact(t, ws, "same content")
	external := filepath.Join(outside, entry.ArtifactID)
	if err := os.WriteFile(external, []byte("same content"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ws.RunID(), filepath.FromSlash(entry.RelativePath))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, path); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Read(entry.RelativePath, 100); err == nil {
		t.Fatal("sandbox followed a symlink to a file with matching content")
	}
	artifactDir := filepath.Dir(path)
	if err := os.Rename(artifactDir, filepath.Join(root, ws.RunID(), "parked-artifacts")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, artifactDir); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Read(entry.RelativePath, 100); err == nil {
		t.Fatal("sandbox followed a symlink that replaced the artifact directory")
	}
	if err := ws.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(external); err != nil || string(data) != "same content" {
		t.Fatalf("cleanup touched the link target: %q, %v", data, err)
	}
}

func TestManifestPublishesCompleteSnapshots(t *testing.T) {
	root := t.TempDir()
	ws := testWorkspace(t, "run-atomic", Options{Root: root, MaxArtifactBytes: 32})
	path := filepath.Join(root, ws.RunID(), manifestName)
	first := writeArtifact(t, ws, "first")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Materialize(Artifact{
		EvidenceID: "ev_large",
		Kind:       "logs",
		Content:    strings.NewReader(strings.Repeat("x", 33)),
	}); err == nil {
		t.Fatal("oversized materialization was accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("failed materialization changed manifest: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, ws.RunID(), artifactDirectory))
	if err != nil || len(entries) != 1 || entries[0].Name() != first.ArtifactID {
		t.Fatalf("failed materialization left a file behind: %v, %v", entries, err)
	}
	audit, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()

	var writers sync.WaitGroup
	writers.Add(8)
	for i := range 8 {
		go func() {
			defer writers.Done()
			_, err := ws.Materialize(Artifact{
				EvidenceID: fmt.Sprintf("ev_%d", i),
				Kind:       "metric",
				Content:    strings.NewReader("sequence"),
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	for range 32 {
		raw, err := fs.ReadFile(audit.FS(), manifestName)
		if err != nil {
			t.Error(err)
			break
		}
		var snapshot Manifest
		if err := json.Unmarshal(raw, &snapshot); err != nil || snapshot.RunID != ws.RunID() || len(snapshot.Artifacts) == 0 {
			t.Errorf("observed incomplete manifest: %s, %v", raw, err)
			break
		}
		for _, entry := range snapshot.Artifacts {
			if info, err := os.Stat(filepath.Join(root, ws.RunID(), filepath.FromSlash(entry.RelativePath))); err != nil || info.Size() != entry.SizeBytes {
				t.Errorf("manifest registered an unpublished artifact: %+v, %v", entry, err)
			}
		}
	}
	writers.Wait()
	if records := ws.List().Artifacts; len(records) != 9 {
		t.Fatalf("concurrent publication lost entries: %+v", records)
	}
}

func TestFailedManifestReplacementRemovesUnpublishedArtifact(t *testing.T) {
	root := t.TempDir()
	ws := testWorkspace(t, "run-rollback", Options{Root: root})
	first := writeArtifact(t, ws, "first")
	dir := filepath.Join(root, ws.RunID())
	path := filepath.Join(dir, manifestName)
	backup := filepath.Join(dir, "previous-manifest.json")
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Materialize(Artifact{
		EvidenceID: "ev_second",
		Kind:       "logs",
		Content:    strings.NewReader("second"),
	}); err == nil {
		t.Fatal("manifest replacement over a directory was accepted")
	}
	for _, dir := range []string{dir, filepath.Join(dir, artifactDirectory)} {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), ".manifest-") ||
				strings.HasPrefix(file.Name(), "art-") && file.Name() != first.ArtifactID {
				t.Fatalf("failed commit left an unpublished file: %s", file.Name())
			}
		}
	}
	records := ws.List().Artifacts
	if len(records) != 1 || records[0] != first {
		t.Fatalf("failed commit changed registered artifacts: %+v", records)
	}
}

func TestWorkspaceRetention(t *testing.T) {
	root := t.TempDir()
	ephemeral := testWorkspace(t, "run-clean", Options{Root: root})
	writeArtifact(t, ephemeral, "removed")
	if err := ephemeral.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, ephemeral.RunID())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral workspace still exists: %v", err)
	}
	options := Options{Root: root, Retention: Retain}
	retained := testWorkspace(t, "run-retained", options)
	entry := writeArtifact(t, retained, "audit")
	if err := retained.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenRetained(retained.RunID(), Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Materialize(Artifact{}); err == nil {
		t.Fatal("audit reader accepted a write")
	}
	data, err := reader.Read(entry.RelativePath, 50)
	if err != nil || string(data) != "audit" {
		t.Fatalf("retained artifact unavailable: %q %v", data, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := retained.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, retained.RunID())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit cleanup did not remove retained workspace: %v", err)
	}
}
