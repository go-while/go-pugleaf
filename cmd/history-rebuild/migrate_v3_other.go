//go:build !(linux || darwin || freebsd)

package main

import "errors"

const v3Supported = false

var errV3Unsupported = errors.New("not supported on this system")

func v3DiskFree(path string) (free, dev uint64, err error) { return 0, 0, errV3Unsupported }

func v3RaiseNoFile(need uint64) (bool, error) { return false, errV3Unsupported }

func v3LockInit(path string) (unlock func(), err error) { return nil, errV3Unsupported }

func v3WarnOwner(dir string) {}
