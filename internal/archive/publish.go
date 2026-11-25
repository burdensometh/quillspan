package archive

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type atomicTarget struct {
	file  *os.File
	dest  string
	stage string
}

func newTarget(destination string) (*atomicTarget, error) {
	base := filepath.Base(destination)
	if base == "." || base == string(filepath.Separator) || destination == "" {
		return nil, errors.New("invalid output file path")
	}
	file, err := os.CreateTemp(filepath.Dir(destination), ".quillspan-*")
	if err != nil {
		return nil, err
	}
	return &atomicTarget{file: file, dest: destination, stage: file.Name()}, nil
}

func (t *atomicTarget) close() {
	if t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}
	if t.stage != "" {
		_ = os.Remove(t.stage)
	}
}

func (t *atomicTarget) publish() error {
	if err := t.file.Sync(); err != nil {
		return fmt.Errorf("sync staged output: %w", err)
	}
	err := t.file.Close()
	t.file = nil
	if err != nil {
		return fmt.Errorf("close staged output: %w", err)
	}
	if err := os.Rename(t.stage, t.dest); err != nil {
		return fmt.Errorf("publish staged output: %w", err)
	}
	t.stage = ""
	return nil
}

func Atomic(output string, produce func(io.Writer) error) error {
	target, err := newTarget(output)
	if err != nil {
		return err
	}
	defer target.close()
	if err := produce(target.file); err != nil {
		return err
	}
	return target.publish()
}

func ImportFile(input io.Reader, output string, options WriteOptions) (WriteReceipt, error) {
	var report WriteReceipt
	err := Atomic(output, func(target io.Writer) error {
		var err error
		report, err = Import(input, target, options)
		return err
	})
	return report, err
}

func (a *Archive) CheckDestination(path string) error {
	if a.file == nil {
		return nil
	}
	destination, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	source, err := a.file.Stat()
	if err != nil {
		return err
	}
	if os.SameFile(source, destination) {
		return errors.New("archive and output identify the same file")
	}
	return nil
}
