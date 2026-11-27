package wasmedge

// #include "shims.h"
import "C"

const (
	// SupportedVersion is the WasmEdge C API version that this package
	// targets.
	SupportedVersion      = "0.18.1"
	SupportedVersionMajor = 0
	SupportedVersionMinor = 18
	SupportedVersionPatch = 1
)

// Version returns the runtime version string that libwasmedge reports.
func Version() string {
	return C.GoString(C.WasmEdge_VersionGet())
}

// VersionMajor returns the runtime major version that libwasmedge reports.
func VersionMajor() uint32 {
	return uint32(C.WasmEdge_VersionGetMajor())
}

// VersionMinor returns the runtime minor version that libwasmedge reports.
func VersionMinor() uint32 {
	return uint32(C.WasmEdge_VersionGetMinor())
}

// VersionPatch returns the runtime patch version that libwasmedge reports.
func VersionPatch() uint32 {
	return uint32(C.WasmEdge_VersionGetPatch())
}
