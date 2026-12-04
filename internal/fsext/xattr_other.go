//go:build !linux && !darwin

package fsext

// NOTE: Extended attributes are not detected here, so a rename can drop them.
func hasExtendedAttributes(string) bool { return false }
