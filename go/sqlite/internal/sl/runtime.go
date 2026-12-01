package sl

import "sync/atomic"

var runtimeMajor, runtimeMinor atomic.Int32

func SetSQLiteRuntimeVersion(major, minor int) {
	runtimeMajor.Store(int32(major))
	runtimeMinor.Store(int32(minor))
}

func Alter353Runtime() bool {
	major, minor := runtimeMajor.Load(), runtimeMinor.Load()
	return major > 3 || (major == 3 && minor >= 53)
}

func Alter354Runtime() bool {
	major, minor := runtimeMajor.Load(), runtimeMinor.Load()
	return major > 3 || (major == 3 && minor >= 54)
}
