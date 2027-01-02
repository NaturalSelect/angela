package sandbox

import (
	"fmt"

	"github.com/landlock-lsm/go-landlock/landlock"
)

// LandlockSandbox restricts the process using the Linux Landlock LSM.
// On platforms or kernels without Landlock support, EnterSandbox
// degrades to a safe no-op rather than failing.
type LandlockSandbox struct{}

// IsInSandbox reports whether EnterSandbox has already restricted
// this process, on either backend; see sandbox.go's entered.
func (LandlockSandbox) IsInSandbox() bool {
	return entered.Load()
}

func (LandlockSandbox) IsSupportMidProcess() bool { return true }

// EnterSandbox applies cfg using Landlock's best-effort mode: it
// enforces as much as the running kernel supports and never fails
// just because a stronger ABI version isn't available. Landlock has
// no way to restrict network access for only this process's
// children, so cfg.AllowNetwork never touches Landlock directly; see
// ShouldRestrictChildNetwork for how it's enforced instead. A second
// call is a no-op. Landlock grants are additive: only a worker with
// verified masks can exclude a subtree of a grant.
func (LandlockSandbox) EnterSandbox(cfg Config) error {
	if len(cfg.Deny) > 0 {
		return fmt.Errorf("enter sandbox: deny rules require a Linux worker with bubblewrap masks: %w", ErrNotSupported)
	}
	if entered.Load() {
		return nil
	}

	return applyLandlock(resolve(cfg).existing(), landlock.V10.BestEffort())
}

// Apply only the grants here. With masks alone, an empty Landlock allowlist
// would inadvertently deny access to everything else.
func applyLandlock(rs ruleSet, abi landlock.Config) error {
	if !rs.empty() {
		rules := make([]landlock.Rule, 0, 5)
		if !rs.hasGrants() {
			// NOTE: Masks enforce the exclusions. Keep unrelated file rights
			// while still restricting pathname sockets on supporting kernels.
			root := landlock.RWDirs("/")
			if landlockABI() >= 2 {
				root = root.WithRefer()
			}
			if landlockABI() >= 5 {
				root = root.WithIoctlDev()
			}
			rules = append(rules, root)
		}
		if len(rs.readDirs) > 0 {
			rules = append(rules, landlock.RODirs(rs.readDirs...).IgnoreIfMissing())
		}
		if len(rs.writeDirs) > 0 {
			rules = append(rules, landlock.RWDirs(rs.writeDirs...).IgnoreIfMissing())
		}
		if len(rs.readFiles) > 0 {
			rules = append(rules, landlock.ROFiles(rs.readFiles...).IgnoreIfMissing())
		}
		if len(rs.writeFiles) > 0 {
			rules = append(rules, landlock.RWFiles(rs.writeFiles...).IgnoreIfMissing())
		}
		if len(rs.unixSockets) > 0 {
			rules = append(rules, landlock.ROFiles(rs.unixSockets...).WithResolveUnix().IgnoreIfMissing())
		}
		if err := abi.RestrictPaths(rules...); err != nil {
			return fmt.Errorf("enter sandbox: restrict paths: %w", err)
		}
	}

	restrictChildNetwork.Store(rs.restrictChildNetwork)
	recordApplied(rs)
	entered.Store(true)
	return nil
}
