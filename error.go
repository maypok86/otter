package otter

const (
	// ErrNotFound should be returned from a Loader.Load/Loader.Reload to indicate that an entry is
	// missing at the underlying data source. This helps the cache to determine
	// if an entry should be deleted.
	//
	// NOTE: this only applies to Cache.Get/Cache.Refresh/Loader.Load/Loader.Reload. For Cache.BulkGet/Cache.BulkRefresh,
	// this works implicitly if you return a map without the key.
	ErrNotFound strError = "otter: the entry was not found in the data source"
)

// errLoaderExited is the error of a load whose loader called runtime.Goexit.
const errLoaderExited strError = "otter: the loader exited the goroutine (runtime.Goexit) without returning"

// errLoadAbandoned is reported to waiters when the clock exits before the loader runs.
const errLoadAbandoned strError = "otter: the load was abandoned: the clock exited the goroutine (runtime.Goexit) before loading"

// errRefreshExited is the error of a refresh that was abandoned: the goroutine that requested it
// exited (runtime.Goexit) in the executor or the clock before the refresh was handed over.
const errRefreshExited strError = "otter: the refresh was abandoned: the goroutine that requested it exited (runtime.Goexit) before handing it to the executor"

// strError allows declaring errors as constants.
type strError string

func (err strError) Error() string { return string(err) }
