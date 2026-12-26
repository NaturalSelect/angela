package common

import (
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/NaturalSelect/angela/internal/filepathext"
)

func StripBashDisplayPrefix(cmd, workingDir string) string {
	if !strings.HasPrefix(cmd, "cd ") || !filepathext.SmartIsAbs(workingDir) {
		return cmd
	}
	workingDir = filepath.ToSlash(workingDir)
	// NOTE: Shell syntax in an unquoted path can change the command.
	if quoted, err := syntax.Quote(workingDir, syntax.LangBash); err != nil || quoted != workingDir {
		return cmd
	}
	return strings.TrimPrefix(cmd, "cd "+workingDir+" && ")
}
