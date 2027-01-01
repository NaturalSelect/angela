package sandbox

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
)

type psecAPI struct {
	querySupport      *windows.LazyProc
	checkVersion      *windows.LazyProc
	createEnvironment *windows.LazyProc
	closeEnvironment  *windows.LazyProc
	support           psec.Support
}

var loadPSEC = sync.OnceValues(func() (*psecAPI, error) {
	dll := windows.NewLazySystemDLL("processmodel.dll")
	api := &psecAPI{
		querySupport:      dll.NewProc("QueryProcessSecurityEnvironmentSupport"),
		checkVersion:      dll.NewProc("IsProcessSecurityEnvironmentVersionSupported"),
		createEnvironment: dll.NewProc("CreateProcessSecurityEnvironment"),
		closeEnvironment:  dll.NewProc("CloseProcessSecurityEnvironment"),
	}
	if err := api.resolve(); err != nil {
		return nil, err
	}
	if err := api.probeVersion(); err != nil {
		return nil, err
	}
	// NOTE: The native query may write eight bytes despite the SDK enum.
	hr, _, _ := api.querySupport.Call(uintptr(unsafe.Pointer(&api.support.Features)))
	if err := psecResult(api.querySupport.Name, hr); err != nil {
		return nil, err
	}
	return api, nil
})

func (api *psecAPI) resolve() error {
	for _, proc := range []*windows.LazyProc{api.querySupport, api.createEnvironment, api.closeEnvironment} {
		if err := proc.Find(); err != nil {
			return fmt.Errorf("%w: PSEC requires %s: %w", ErrNotSupported, proc.Name, err)
		}
	}
	return nil
}

func (api *psecAPI) probeVersion() error {
	if err := api.checkVersion.Find(); err != nil {
		// NOTE: The original PSEC 1.0 API predates the version query.
		if errors.Is(err, windows.ERROR_PROC_NOT_FOUND) {
			return nil
		}
		return fmt.Errorf("resolve %s: %w", api.checkVersion.Name, err)
	}
	var available byte
	hr, _, _ := api.checkVersion.Call(psec.Major, uintptr(unsafe.Pointer(&available)), uintptr(unsafe.Pointer(&api.support.Minor)))
	return api.versionResult(hr, available)
}

func (api *psecAPI) versionResult(hr uintptr, available byte) error {
	if err := psecResult(api.checkVersion.Name, hr); err != nil {
		return err
	}
	if available == 0 {
		return fmt.Errorf("PSEC major version %d unavailable: %w", psec.Major, ErrNotSupported)
	}
	return nil
}

func psecResult(operation string, result uintptr) error {
	if int32(result) >= 0 {
		return nil
	}
	hr := uint32(result)
	if hr == 0x80004001 || hr == 0x80070078 {
		return fmt.Errorf("%s unavailable (HRESULT 0x%08X): %w", operation, hr, ErrNotSupported)
	}
	if hr&0xffff0000 == 0x80070000 {
		return fmt.Errorf("%s (HRESULT 0x%08X): %w", operation, hr, windows.Errno(hr&0xffff))
	}
	return fmt.Errorf("%s: HRESULT 0x%08X", operation, hr)
}

type psecEnvironment struct {
	api    *psecAPI
	handle windows.Handle
}

func (api *psecAPI) create(policy []byte) (*psecEnvironment, error) {
	if len(policy) == 0 || len(policy) > math.MaxUint32 {
		return nil, fmt.Errorf("invalid PSEC policy size: %d", len(policy))
	}
	env := &psecEnvironment{api: api}
	hr, _, _ := api.createEnvironment.Call(uintptr(unsafe.Pointer(&policy[0])), uintptr(len(policy)), 0, uintptr(unsafe.Pointer(&env.handle)))
	runtime.KeepAlive(policy)
	if err := psecResult(api.createEnvironment.Name, hr); err != nil {
		return nil, err
	}
	if env.handle == 0 || env.handle == windows.InvalidHandle {
		return nil, fmt.Errorf("%s returned an invalid handle", api.createEnvironment.Name)
	}
	return env, nil
}

func (env *psecEnvironment) attach(attributes *windows.ProcThreadAttributeListContainer) error {
	const securityEnvironmentAttribute = 0x00020023
	if err := attributes.Update(securityEnvironmentAttribute, unsafe.Pointer(&env.handle), unsafe.Sizeof(env.handle)); err != nil {
		return fmt.Errorf("attach PSEC environment: %w", err)
	}
	return nil
}

func (env *psecEnvironment) close() {
	env.api.closeEnvironment.Call(uintptr(env.handle))
}
