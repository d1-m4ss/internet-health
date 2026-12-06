//go:build !linux

package maint

import "syscall"

func frsize(st *syscall.Statfs_t) int64 { return int64(st.Bsize) }
