package engine

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
)

// writeReport writes the report text to <RunDir>/reports/<key16>-<attempt>.md
// and fsyncs it; it must happen before the settle line that references it.
// It returns the path relative to RunDir, slash-separated.
func (r *runner) writeReport(call Call, text string) (string, error) {
	rel := path.Join("reports", fmt.Sprintf("%s-%d.md", call.Key[:16], call.Attempt))
	if err := writeFileSync(filepath.Join(r.cfg.RunDir, filepath.FromSlash(rel)), []byte(text)); err != nil {
		return "", err
	}
	return rel, nil
}

// writeArtifact makes the call's artifact file hold exactly the report text.
// It runs after the settle line, and again on replay when the artifact is
// missing or differs. A relative artifact path resolves against WorkDir.
func (r *runner) writeArtifact(call Call, reportRel string) error {
	if call.Options.Artifact == "" || reportRel == "" {
		return nil
	}
	content, err := os.ReadFile(filepath.Join(r.cfg.RunDir, filepath.FromSlash(reportRel)))
	if err != nil {
		return fmt.Errorf("artifact %s: reading report: %w", call.Options.Artifact, err)
	}
	target := call.Options.Artifact
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.cfg.WorkDir, target)
	}
	if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, content) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".drover-artifact-")
	if err != nil {
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return fmt.Errorf("artifact %s: %w", call.Options.Artifact, err)
	}
	return nil
}

func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
