package sl

import "sync/atomic"

var runtimeMajor, runtimeMinor, runtimePatch atomic.Int32

func SetSQLiteRuntimeVersion(major, minor, patch int) {
	runtimeMajor.Store(int32(major))
	runtimeMinor.Store(int32(minor))
	runtimePatch.Store(int32(patch))
}

func Alter353Runtime() bool {
	major, minor := runtimeMajor.Load(), runtimeMinor.Load()
	return major > 3 || (major == 3 && minor >= 53)
}

// AlterCheckRuntime reports whether named CHECK constraints can be edited in
// place. SQLite 3.53.0 introduced that but does not recognise a quoted name in
// DROP CONSTRAINT, and rendered names are always quoted.
func AlterCheckRuntime() bool {
	return Alter353Runtime() &&
		(runtimeMajor.Load() > 3 || runtimeMinor.Load() > 53 || runtimePatch.Load() >= 1)
}

func Alter354Runtime() bool {
	major, minor := runtimeMajor.Load(), runtimeMinor.Load()
	return major > 3 || (major == 3 && minor >= 54)
}
