package sandbox

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
)

func VerifyWorkerStatus(policy Policy, st Status, noDocker bool) error {
	expected := CurrentStatus(noDocker || policy.Enabled)
	if st.Backend != expected.Backend {
		return fmt.Errorf("expected %s worker, received %s", expected.Backend, st.Backend)
	}
	if !policy.Enabled {
		if st.Active != (st.Backend == BackendDocker) || st.FilesystemRestricted || st.BlocksChildNetwork || len(st.Deny) > 0 {
			return errors.New("unexpected confinement in off-mode worker")
		}
		return nil
	}
	if !st.Active || st.Backend == BackendNone || st.Backend == BackendDocker || st.Backend == BackendLandlock && (st.LandlockABI == 0 || st.LandlockABI != expected.LandlockABI) {
		return fmt.Errorf("native sandbox not active: %s", st.Backend)
	}
	cfg := policy.Config
	if !slices.Equal(st.Deny, cfg.Deny) || st.BlocksChildNetwork == cfg.AllowNetwork {
		return errors.New("worker denial or network rules differ from requested policy")
	}
	if runtime.GOOS == "windows" {
		// NOTE: The parent verifies canonical grants during suspended launch.
		if !st.FilesystemRestricted {
			return errors.New("worker has no PSEC file rules")
		}
		return nil
	}
	rs := resolve(cfg).existing()
	if st.FilesystemRestricted != !rs.empty() || !slices.Equal(st.ReadDirs, rs.readDirs) || !slices.Equal(st.WriteDirs, rs.writeDirs) || !slices.Equal(st.ReadFiles, withoutPaths(rs.readFiles, safeDevReadFiles)) || !slices.Equal(st.WriteFiles, withoutPaths(rs.writeFiles, safeDevWriteFiles)) || !slices.Equal(st.UnixSockets, rs.unixSockets) {
		return errors.New("worker grants differ from requested policy")
	}
	return nil
}
