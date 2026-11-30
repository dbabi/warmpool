package egress

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// CheckDir refuses a gateway dir that warmpoold, as root, must not trust:
// a symlink, a dir that uid does not own, or one that group or others can
// write. Any of those would let another user put a socket where warmpoold
// dials.
func CheckDir(dir string, uid uint32) error {
	dir = filepath.Clean(dir) // Lstat of "link/" or "link/." follows the link
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("egress: gateway dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("egress: gateway dir %s is not a directory (a symlink is refused)", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("egress: gateway dir %s: no owner", dir)
	}
	if st.Uid != uid {
		return fmt.Errorf("egress: gateway dir %s is owned by uid %d, not the gateway's uid %d", dir, st.Uid, uid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("egress: gateway dir %s is writable by group or others (%v)", dir, fi.Mode().Perm())
	}
	return nil
}
