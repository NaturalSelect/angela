//go:build !linux && !darwin

package fsext

import "os"

// NOTE: Extended attributes are not copied here, so a rename drops them.
func copyExtendedAttributes(string, *os.File) error { return nil }
