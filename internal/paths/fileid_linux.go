package paths

import "golang.org/x/sys/unix"

// RenameNoReplace atomically refuses to overwrite an existing destination.
func RenameNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

// StatID follows symlinks like os.Stat.
func StatID(path string) (FileID, error) {
	var st unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_INO|unix.STATX_BTIME, &st)
	if err == unix.ENOSYS || err == unix.EPERM {
		// Older kernels and some sandboxes only support stat.
		var s unix.Stat_t
		err := unix.Stat(path, &s)
		return FileID{Dev: uint64(s.Dev), Ino: uint64(s.Ino)}, err
	}
	if err != nil {
		return FileID{}, err
	}
	id := FileID{Dev: unix.Mkdev(st.Dev_major, st.Dev_minor), Ino: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		id.Birth = uint64(st.Btime.Sec)*1e9 + uint64(st.Btime.Nsec)
	}
	return id, nil
}
