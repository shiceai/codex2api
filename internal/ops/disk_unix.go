//go:build linux || darwin

package ops

import "golang.org/x/sys/unix"

// diskUsage 返回 dir 所在文件系统的总容量和本进程能用的剩余空间（字节）。
func diskUsage(dir string) (total, avail int64, ok bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bs := int64(st.Bsize) // Bsize 的类型各平台不同（Linux 是 int64，macOS 是 uint32）
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs, true
}
