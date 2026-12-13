package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	DefaultRoot             = "data/sandboxes"
	DefaultMaxArtifactBytes = 64 << 20
	maxArtifactCount        = 256
	maxManifestBytes        = 1 << 20
	manifestName            = "manifest.json"
	artifactDirectory       = "artifacts"
)

type RetentionPolicy string

const (
	RemoveOnClose RetentionPolicy = "remove_on_close"
	Retain        RetentionPolicy = "retain"
)

type Options struct {
	Root             string
	Retention        RetentionPolicy
	MaxArtifactBytes int64
}

type Artifact struct {
	EvidenceID string
	Kind       string
	Content    io.Reader
	Truncated  bool
}

type Entry struct {
	ArtifactID   string    `json:"artifact_id"`
	EvidenceID   string    `json:"evidence_id"`
	Kind         string    `json:"kind"`
	RelativePath string    `json:"relative_path"`
	SizeBytes    int64     `json:"size_bytes"`
	SHA256       string    `json:"sha256"`
	Truncated    bool      `json:"truncated"`
	CreatedAt    time.Time `json:"created_at"`
}

type Manifest struct {
	RunID     string  `json:"run_id"`
	Artifacts []Entry `json:"artifacts"`
}

type Workspace struct {
	mu       sync.RWMutex
	options  Options
	path     string
	root     *os.Root
	identity fs.FileInfo
	dir      fs.FileInfo
	manifest Manifest
	readOnly bool
	closed   bool
	cleaned  bool
}

var (
	validRunID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	validLabel    = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	validArtifact = regexp.MustCompile(`^art-[a-f0-9]{32}$`)
)

// Open creates a unique workspace for a new run.
func Open(runID string, options Options) (*Workspace, error) {
	return open(runID, options, false)
}

// OpenRetained opens a previously published manifest and artifacts for audit.
func OpenRetained(runID string, options Options) (*Workspace, error) {
	return open(runID, options, true)
}

func open(runID string, options Options, readOnly bool) (_ *Workspace, err error) {
	if !validRunID.MatchString(runID) {
		return nil, fmt.Errorf("invalid sandbox run ID %q", runID)
	}
	if options.Root == "" {
		options.Root = DefaultRoot
	}
	if options.Retention == "" {
		options.Retention = RemoveOnClose
	}
	if options.Retention != Retain && options.Retention != RemoveOnClose {
		return nil, fmt.Errorf("invalid sandbox retention %q", options.Retention)
	}
	if options.MaxArtifactBytes == 0 {
		options.MaxArtifactBytes = DefaultMaxArtifactBytes
	}
	if options.MaxArtifactBytes < 0 || options.MaxArtifactBytes > DefaultMaxArtifactBytes {
		return nil, fmt.Errorf("sandbox maximum artifact bytes must be between 1 and %d", DefaultMaxArtifactBytes)
	}
	base, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, err
	}
	if !readOnly {
		if err := os.MkdirAll(base, 0700); err != nil {
			return nil, err
		}
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if !readOnly {
		if err := parent.Mkdir(runID, 0700); err != nil {
			return nil, fmt.Errorf("create sandbox run: %w", err)
		}
	}
	path := filepath.Join(base, runID)
	info, err := parent.Lstat(runID)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("sandbox run directory must be a real directory")
	}
	root, err := parent.OpenRoot(runID)
	if err != nil {
		return nil, err
	}
	ws := &Workspace{
		options:  options,
		path:     path,
		root:     root,
		identity: info,
		manifest: Manifest{RunID: runID, Artifacts: []Entry{}},
		readOnly: readOnly,
	}
	defer func() {
		if err == nil {
			return
		}
		err = errors.Join(err, ws.root.Close())
		if !readOnly {
			err = errors.Join(err, ws.removeWorkspace())
		}
	}()
	actual, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, actual) {
		return nil, fmt.Errorf("sandbox run directory changed while opening")
	}
	if !readOnly {
		if err := root.Mkdir(artifactDirectory, 0700); err != nil {
			return nil, err
		}
	}
	ws.dir, err = root.Lstat(artifactDirectory)
	if err != nil {
		return nil, err
	}
	if !ws.dir.IsDir() {
		return nil, fmt.Errorf("sandbox artifact directory must be a real directory")
	}
	if readOnly {
		if err := ws.loadManifest(runID); err != nil {
			return nil, err
		}
	} else if err := ws.publish(ws.manifest); err != nil {
		return nil, err
	}
	return ws, nil
}

func (ws *Workspace) RunID() string {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	return ws.manifest.RunID
}

func (ws *Workspace) WorkingDirectory() (string, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	if ws.closed || ws.readOnly {
		return "", fmt.Errorf("sandbox is not an active workspace")
	}
	if err := ws.checkPath(); err != nil {
		return "", err
	}
	return ws.path, nil
}

func (ws *Workspace) List() Manifest {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	return Manifest{
		RunID:     ws.manifest.RunID,
		Artifacts: slices.Clone(ws.manifest.Artifacts),
	}
}

func (ws *Workspace) Materialize(artifact Artifact) (_ Entry, err error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.closed || ws.readOnly {
		return Entry{}, fmt.Errorf("sandbox cannot materialize in a closed or audit workspace")
	}
	if !validLabel.MatchString(artifact.EvidenceID) || !validLabel.MatchString(artifact.Kind) || artifact.Content == nil {
		return Entry{}, fmt.Errorf("artifact requires valid evidence ID, kind and content")
	}
	if len(ws.manifest.Artifacts) >= maxArtifactCount {
		return Entry{}, fmt.Errorf("sandbox artifact count exceeds %d", maxArtifactCount)
	}
	dir, err := ws.openArtifacts()
	if err != nil {
		return Entry{}, err
	}
	defer dir.Close()

	id := "art-" + randomName()
	file, err := dir.OpenFile(id, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Entry{}, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeArtifact(dir, id))
		}
	}()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(artifact.Content, ws.options.MaxArtifactBytes+1))
	if err == nil && size > ws.options.MaxArtifactBytes {
		err = fmt.Errorf("artifact exceeds %d bytes", ws.options.MaxArtifactBytes)
	}
	if err == nil {
		err = file.Chmod(0400)
	}
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return Entry{}, err
	}
	entry := Entry{
		ArtifactID:   id,
		EvidenceID:   artifact.EvidenceID,
		Kind:         artifact.Kind,
		RelativePath: artifactDirectory + "/" + id,
		SizeBytes:    size,
		SHA256:       hex.EncodeToString(hash.Sum(nil)),
		Truncated:    artifact.Truncated,
		CreatedAt:    time.Now().UTC(),
	}
	next := ws.manifest
	next.Artifacts = append(slices.Clone(next.Artifacts), entry)
	if err := ws.publish(next); err != nil {
		return Entry{}, err
	}
	ws.manifest = next
	return entry, nil
}

func (ws *Workspace) Read(relativePath string, maxBytes int64) ([]byte, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	if ws.closed {
		return nil, fmt.Errorf("sandbox is closed")
	}
	id, ok := strings.CutPrefix(relativePath, artifactDirectory+"/")
	if !ok || !validArtifact.MatchString(id) {
		return nil, fmt.Errorf("invalid sandbox artifact path %q", relativePath)
	}
	index := slices.IndexFunc(ws.manifest.Artifacts, func(entry Entry) bool {
		return entry.RelativePath == relativePath
	})
	if index < 0 {
		return nil, fmt.Errorf("artifact path %q is not registered", relativePath)
	}
	entry := ws.manifest.Artifacts[index]
	limit := min(maxBytes, ws.options.MaxArtifactBytes)
	if limit <= 0 || entry.SizeBytes > limit {
		return nil, fmt.Errorf("artifact exceeds read limit")
	}
	dir, err := ws.openArtifacts()
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Lstat(id)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != entry.SizeBytes {
		return nil, fmt.Errorf("artifact is not a regular file of the registered size")
	}
	data, err := readFile(dir, id, info, entry.SizeBytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != entry.SizeBytes || hex.EncodeToString(sum[:]) != entry.SHA256 {
		return nil, fmt.Errorf("artifact content does not match its manifest")
	}
	return data, nil
}

func (ws *Workspace) Close() error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	err := ws.closeHandle()
	if !ws.readOnly && ws.options.Retention == RemoveOnClose {
		err = errors.Join(err, ws.removeWorkspace())
	}
	return err
}

// Cleanup explicitly deletes the workspace owned by this handle.
func (ws *Workspace) Cleanup() error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.readOnly {
		return fmt.Errorf("an audit workspace cannot be removed through its reader")
	}
	return errors.Join(ws.closeHandle(), ws.removeWorkspace())
}

func (ws *Workspace) closeHandle() error {
	if ws.closed {
		return nil
	}
	ws.closed = true
	return ws.root.Close()
}

func (ws *Workspace) removeWorkspace() error {
	if ws.cleaned {
		return nil
	}
	if err := ws.checkPath(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			ws.cleaned = true
			return nil
		}
		return err
	}
	if err := ws.removeArtifacts(); err != nil {
		return err
	}
	if err := os.RemoveAll(ws.path); err != nil {
		return err
	}
	ws.cleaned = true
	return nil
}

func (ws *Workspace) removeArtifacts() error {
	if len(ws.manifest.Artifacts) == 0 {
		return nil
	}
	root, err := os.OpenRoot(ws.path)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, ws.identity) {
		return fmt.Errorf("sandbox run directory changed during cleanup")
	}
	dir, err := openArtifactDirectory(root, ws.dir)
	if err != nil {
		// Recursive removal can unlink a replaced directory entry without following it.
		return nil
	}
	defer dir.Close()
	for _, entry := range ws.manifest.Artifacts {
		if err := removeArtifact(dir, entry.ArtifactID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (ws *Workspace) openArtifacts() (*os.Root, error) {
	return openArtifactDirectory(ws.root, ws.dir)
}

func openArtifactDirectory(root *os.Root, expected fs.FileInfo) (*os.Root, error) {
	info, err := root.Lstat(artifactDirectory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !os.SameFile(info, expected) {
		return nil, fmt.Errorf("sandbox artifact directory changed")
	}
	dir, err := root.OpenRoot(artifactDirectory)
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		dir.Close()
		return nil, fmt.Errorf("sandbox artifact directory changed while opening")
	}
	return dir, nil
}

func (ws *Workspace) checkPath() error {
	info, err := os.Lstat(ws.path)
	if err != nil {
		return err
	}
	if !info.IsDir() || !os.SameFile(info, ws.identity) {
		return fmt.Errorf("sandbox run directory changed")
	}
	return nil
}

func (ws *Workspace) publish(manifest Manifest) (err error) {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	name := ".manifest-" + randomName()
	file, err := ws.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, ws.root.Remove(name))
		}
	}()
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := ws.checkPath(); err != nil {
		return err
	}
	// Both names are server-generated children of the same private directory.
	return os.Rename(filepath.Join(ws.path, name), filepath.Join(ws.path, manifestName))
}

func (ws *Workspace) loadManifest(runID string) error {
	info, err := ws.root.Lstat(manifestName)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("sandbox manifest must be a regular file")
	}
	data, err := readFile(ws.root, manifestName, info, maxManifestBytes)
	if err != nil {
		return err
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	if manifest.RunID != runID || len(manifest.Artifacts) > maxArtifactCount {
		return fmt.Errorf("invalid sandbox manifest for run %q", runID)
	}
	seen := make(map[string]bool, len(manifest.Artifacts))
	for _, entry := range manifest.Artifacts {
		sum, err := hex.DecodeString(entry.SHA256)
		if !validArtifact.MatchString(entry.ArtifactID) || entry.RelativePath != artifactDirectory+"/"+entry.ArtifactID ||
			seen[entry.ArtifactID] || !validLabel.MatchString(entry.EvidenceID) || !validLabel.MatchString(entry.Kind) ||
			entry.SizeBytes < 0 || entry.SizeBytes > DefaultMaxArtifactBytes || err != nil || len(sum) != sha256.Size || entry.CreatedAt.IsZero() {
			return fmt.Errorf("invalid sandbox artifact entry")
		}
		seen[entry.ArtifactID] = true
	}
	ws.manifest = manifest
	return nil
}

func readFile(root *os.Root, name string, info fs.FileInfo, limit int64) ([]byte, error) {
	if info.Size() > limit {
		return nil, fmt.Errorf("sandbox file exceeds read limit")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return nil, fmt.Errorf("sandbox file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, fmt.Errorf("sandbox file exceeds read limit")
	}
	return data, err
}

func randomName() string {
	var data [16]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

type workspaceKey struct{}

type captureToolResultsKey struct{}

func WithWorkspace(ctx context.Context, ws *Workspace) context.Context {
	return context.WithValue(ctx, workspaceKey{}, ws)
}

func FromContext(ctx context.Context) *Workspace {
	ws, _ := ctx.Value(workspaceKey{}).(*Workspace)
	return ws
}

func WithToolCapture(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, captureToolResultsKey{}, enabled)
}

func ToolCaptureWorkspace(ctx context.Context) *Workspace {
	enabled, _ := ctx.Value(captureToolResultsKey{}).(bool)
	if enabled {
		return FromContext(ctx)
	}
	return nil
}
