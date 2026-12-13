package consolidation

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/gogf/gf/v2/database/gdb"
)

var (
	ErrReviewConflict = errors.New("candidate review conflicts with its current state")
	ErrOff            = errors.New("consolidation is off")
)

// ApproveCandidate records authorization before publishing. Retrying the same
// approval can resume publication or rerun the idempotent index callback.
func (e *Engine) ApproveCandidate(ctx context.Context, candidateID, reviewer, note string) error {
	candidate, publish, err := e.review(ctx, candidateID, reviewer, note, Approved)
	if err != nil || !publish || e.config.Mode != Active {
		return err
	}
	var paths []string
	err = e.store.db.Transaction(ctx, func(_ context.Context, tx gdb.TX) error {
		// Take the SQLite write lock before checking or changing the document set.
		result, err := tx.Exec(`UPDATE consolidation_candidates SET updated_at = updated_at
			WHERE candidate_id = ? AND state = 'approved' AND publish_requested = 1`, candidateID)
		if err := requireUpdated(result, err, "candidate no longer authorized for publication"); err != nil {
			return err
		}
		row, err := tx.GetOne(`SELECT published_path FROM consolidation_candidates WHERE candidate_id = ?`, candidateID)
		if err != nil {
			return err
		}
		candidate.PublishedPath = row["published_path"].String()
		if candidate.PublishedPath == "" {
			if !time.Now().Before(candidate.ValidUntil) {
				return fmt.Errorf("%w: candidate validity expired before publication", ErrReviewConflict)
			}
			candidate.PublishedPath, err = publishCandidate(e.config.DocumentDir, candidate)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE consolidation_candidates SET published_path = ?, updated_at = ? WHERE candidate_id = ?`,
				candidate.PublishedPath, timestamp(time.Now()), candidateID); err != nil {
				return err
			}
		}
		paths = []string{candidate.PublishedPath}
		if candidate.SupersededSource != "" {
			previous := filepath.Join(e.config.DocumentDir, filepath.FromSlash(candidate.SupersededSource))
			if _, err := tx.Exec(`UPDATE consolidation_candidates SET state = 'superseded', updated_at = ?
				WHERE published_path = ? AND state = 'approved' AND candidate_id <> ?`, timestamp(time.Now()), previous, candidateID); err != nil {
				return err
			}
			paths = append(paths, previous)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("publish approved candidate: %w", err)
	}
	if e.index != nil {
		if err := e.index(ctx, paths); err != nil {
			return fmt.Errorf("refresh knowledge index for approved candidate: %w", err)
		}
	}
	return nil
}

func (e *Engine) RejectCandidate(ctx context.Context, candidateID, reviewer, note string) error {
	_, _, err := e.review(ctx, candidateID, reviewer, note, Rejected)
	return err
}

func (e *Engine) review(ctx context.Context, id, reviewer, note string, state State) (Candidate, bool, error) {
	if e.config.Mode == Off {
		return Candidate{}, false, ErrOff
	}
	reviewer = cleanText(reviewer)
	if reviewer == "" || strings.ContainsAny(reviewer, "\x00\r\n") {
		return Candidate{}, false, fmt.Errorf("candidate review requires a reviewer")
	}
	note = cleanText(note)
	var candidate Candidate
	var publish bool
	err := e.store.db.Transaction(ctx, func(_ context.Context, tx gdb.TX) error {
		now := time.Now().UTC()
		result, err := tx.Exec(`UPDATE consolidation_candidates SET state = ?, reviewed_by = ?, reviewed_at = ?, review_note = ?, updated_at = ?,
			publish_requested = CASE WHEN ? = 'approved' AND ? = 'active' AND kind IN ('pattern','runbook_draft') THEN 1 ELSE 0 END
			WHERE candidate_id = ? AND state = 'pending_review'`, state, reviewer, timestamp(now), note, timestamp(now), state, e.config.Mode, id)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return err
		}
		row, err := tx.GetOne(`SELECT * FROM consolidation_candidates WHERE candidate_id = ?`, id)
		if err != nil {
			return err
		}
		candidate, err = decodeCandidate(row)
		if err != nil {
			return err
		}
		publish = row["publish_requested"].Bool()
		if updated == 0 && (state != Approved || candidate.State != Approved || candidate.ReviewedBy != reviewer || candidate.ReviewNote != note) {
			return fmt.Errorf("%w: %s", ErrReviewConflict, candidate.State)
		}
		if publish && updated == 1 {
			if err := validateDraftShape(candidate); err != nil {
				return err
			}
			if !now.Before(candidate.ValidUntil) {
				return fmt.Errorf("%w: candidate validity expired before approval", ErrReviewConflict)
			}
		}
		return nil
	})
	return candidate, publish, err
}

func publishCandidate(docDir string, candidate Candidate) (string, error) {
	if decoded, err := hex.DecodeString(candidate.CandidateID); err != nil || len(decoded) != 16 {
		return "", fmt.Errorf("invalid candidate ID for document publication")
	}
	if err := os.MkdirAll(docDir, 0o755); err != nil {
		return "", err
	}
	rootPath, err := filepath.EvalSymlinks(docDir)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir("consolidation", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := checkPath(root, "consolidation", true); err != nil {
		return "", err
	}
	directory := filepath.Join("consolidation", candidate.CandidateID)
	relativePath := filepath.Join(directory, "summary.md")
	publishedPath := filepath.Join(docDir, relativePath)
	metadata, err := policyJSON(documentpolicy.Record{
		State: "current", Version: candidate.CandidateID,
		VerifiedBy: candidate.ReviewedBy, VerifiedAt: timestamp(candidate.ReviewedAt),
		ValidFrom: timestamp(candidate.ValidFrom), ValidUntil: timestamp(candidate.ValidUntil),
	})
	if err != nil {
		return "", err
	}
	var previousMetadata []byte
	var previousSidecar string
	if candidate.SupersededSource != "" {
		previous := filepath.FromSlash(candidate.SupersededSource)
		if !documentPath(previous) || filepath.Clean(previous) == relativePath {
			return "", fmt.Errorf("invalid superseded source")
		}
		if err := checkPath(root, previous, false); err != nil {
			return "", err
		}
		previousSidecar = previous + ".meta.json"
		previousMetadata, err = deprecatedMetadata(root, previousSidecar, filepath.ToSlash(relativePath))
		if err != nil {
			return "", err
		}
	}
	body := fmt.Appendf(nil, "# %s\n\n%s\n", strings.Join(strings.Fields(candidate.Title), " "), cleanText(candidate.MarkdownContent))
	if candidate.MarkdownContent == "" {
		body = fmt.Appendf(nil, "# %s\n\n%s\n", strings.Join(strings.Fields(candidate.Title), " "), cleanText(candidate.Summary))
	}
	if err := publishPair(rootPath, directory, body, metadata); err != nil {
		return "", err
	}
	if previousMetadata != nil {
		if err := replaceSidecar(filepath.Join(rootPath, previousSidecar), previousMetadata); err != nil {
			return "", err
		}
	}
	return publishedPath, nil
}

func checkPath(root *os.Root, name string, directory bool) error {
	parent := filepath.Dir(name)
	if parent != "." {
		if err := checkPath(root, parent, true); err != nil {
			return err
		}
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if (directory && !info.IsDir()) || (!directory && !info.Mode().IsRegular()) {
		return fmt.Errorf("unexpected file type for document path %q", name)
	}
	return nil
}

func deprecatedMetadata(root *os.Root, sidecar, replacement string) ([]byte, error) {
	var previous documentpolicy.Record
	err := checkPath(root, sidecar, false)
	if err == nil {
		file, openErr := root.Open(sidecar)
		if openErr != nil {
			return nil, openErr
		}
		defer file.Close()
		previous, err = documentpolicy.Decode(file)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if previous.SupersededBy != "" && previous.SupersededBy != replacement {
		return nil, fmt.Errorf("document already has a different replacement")
	}
	previous.State = "deprecated"
	previous.SupersededBy = replacement
	return policyJSON(previous)
}

func policyJSON(record documentpolicy.Record) ([]byte, error) {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, err := documentpolicy.Decode(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func publishPair(rootPath, directory string, markdown, metadata []byte) error {
	target := filepath.Join(rootPath, directory)
	if info, err := os.Lstat(target); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("publication destination already exists: %s", directory)
		}
		for _, item := range []struct {
			name string
			data []byte
		}{
			{"summary.md", markdown},
			{"summary.md.meta.json", metadata},
		} {
			path := filepath.Join(target, item.name)
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("publication destination is not a regular file: %s", item.name)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !bytes.Equal(data, item.data) {
				return fmt.Errorf("publication would overwrite an existing document")
			}
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Stage outside the indexed document tree and expose both files with one rename.
	staging, err := os.MkdirTemp(filepath.Dir(rootPath), ".consolidation-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := writeSynced(filepath.Join(staging, "summary.md"), markdown); err != nil {
		return err
	}
	if err := writeSynced(filepath.Join(staging, "summary.md.meta.json"), metadata); err != nil {
		return err
	}
	return os.Rename(staging, target)
}

func writeSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return syncAndClose(file, data)
}

func syncAndClose(file *os.File, data []byte) error {
	_, err := file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func replaceSidecar(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".metadata-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := syncAndClose(file, data); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
