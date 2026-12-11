package flow

import "strconv"

// FileReadError identifies a temporarily unreadable repository flow file.
// The path is relative to the observed worktree.
type FileReadError struct {
	Path string
}

func (e *FileReadError) Error() string {
	return "cannot read repository flow path " + strconv.Quote(e.Path)
}

func (e *FileReadError) Unwrap() error {
	return ErrObservationUnavailable
}
