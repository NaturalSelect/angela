//go:build linux

package fsext

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	aclXattrName   = "system.posix_acl_access"
	aclVersion     = 2
	aclUserObj     = 0x01
	aclUser        = 0x02
	aclGroupObj    = 0x04
	aclMask        = 0x10
	aclOther       = 0x20
	aclUndefinedID = 0xffffffff
)

type aclEntry struct {
	tag  uint16
	perm uint16
	id   uint32
}

// encodeACL builds the value the kernel stores for a POSIX access ACL.
func encodeACL(entries ...aclEntry) []byte {
	buf := binary.LittleEndian.AppendUint32(nil, aclVersion)
	for _, e := range entries {
		buf = binary.LittleEndian.AppendUint16(buf, e.tag)
		buf = binary.LittleEndian.AppendUint16(buf, e.perm)
		buf = binary.LittleEndian.AppendUint32(buf, e.id)
	}
	return buf
}

// An ACL entry for a user is access the file's owner granted. Losing it on
// an edit silently changes who can read the file.
func TestUpdateFileKeepsPOSIXACL(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shared.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	acl := encodeACL(
		aclEntry{aclUserObj, 6, aclUndefinedID},
		aclEntry{aclUser, 4, 12345},
		aclEntry{aclGroupObj, 4, aclUndefinedID},
		aclEntry{aclMask, 4, aclUndefinedID},
		aclEntry{aclOther, 4, aclUndefinedID},
	)
	requireXattrSupported(t, unix.Setxattr(path, aclXattrName, acl, 0))
	want := xattrValue(t, path, aclXattrName)
	before, err := os.Stat(path)
	require.NoError(t, err)
	var locks *FileLocks

	err = locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
	require.Equal(t, want, xattrValue(t, path, aclXattrName))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.Mode(), after.Mode(), "restoring the ACL must not shift the mode bits the mask shows")
	require.False(t, os.SameFile(before, after), "an ACL must not push the write in place")
}
