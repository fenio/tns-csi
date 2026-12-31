package driver

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

// newSidecarTestDirs returns a socket path and a registration directory. They are relative
// to a new working directory, because t.TempDir() can exceed the length limit of a Unix
// socket path.
func newSidecarTestDirs(t *testing.T) (socket, registrationDir string) {
	t.Helper()

	t.Chdir(t.TempDir())
	if err := os.Mkdir("registration", 0o755); err != nil {
		t.Fatal(err)
	}
	return "csi.sock", "registration"
}

func modeAndGroup(t *testing.T, path string) (mode fs.FileMode, gid int) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no ownership information for %s", path)
	}
	return info.Mode().Perm(), int(stat.Gid)
}

// otherGroup returns a group the test may give files to that they don't already have.
func otherGroup(t *testing.T, current int) int {
	t.Helper()

	if os.Getuid() == 0 {
		return current + 1
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, gid := range groups {
		if gid != current && gid != 0 {
			return gid
		}
	}
	t.Skip("needs root or a second group")
	return 0
}

func TestListenSharesSocketWithSidecars(t *testing.T) {
	socket, registrationDir := newSidecarTestDirs(t)
	_, current := modeAndGroup(t, registrationDir)
	gid := otherGroup(t, current)

	d := &Driver{config: Config{SidecarGID: gid, RegistrationDir: registrationDir}}
	listener, err := d.listen("unix", socket)
	if err != nil {
		t.Fatalf("listen() error = %v", err)
	}
	defer func() { _ = listener.Close() }()

	if mode, group := modeAndGroup(t, socket); mode != 0o660 || group != gid {
		t.Errorf("socket is %v with group %d, want 0660 with group %d", mode, group, gid)
	}
	if mode, group := modeAndGroup(t, registrationDir); mode != 0o770 || group != gid {
		t.Errorf("registration directory is %v with group %d, want 0770 with group %d", mode, group, gid)
	}
}

func TestListenLeavesPermissionsAloneByDefault(t *testing.T) {
	socket, registrationDir := newSidecarTestDirs(t)
	wantMode, wantGroup := modeAndGroup(t, registrationDir)

	d := &Driver{config: Config{RegistrationDir: registrationDir}}
	listener, err := d.listen("unix", socket)
	if err != nil {
		t.Fatalf("listen() error = %v", err)
	}
	defer func() { _ = listener.Close() }()

	if mode, group := modeAndGroup(t, registrationDir); mode != wantMode || group != wantGroup {
		t.Errorf("registration directory is %v with group %d, want %v with group %d", mode, group, wantMode, wantGroup)
	}
	if mode, _ := modeAndGroup(t, socket); mode == 0o660 {
		t.Errorf("socket is %v, want the mode it was created with", mode)
	}
}

func TestListenFailsWithoutRegistrationDir(t *testing.T) {
	socket, registrationDir := newSidecarTestDirs(t)

	d := &Driver{config: Config{SidecarGID: os.Getgid() + 1, RegistrationDir: registrationDir + "-missing"}}
	if _, err := d.listen("unix", socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("listen() error = %v, want %v", err, fs.ErrNotExist)
	}
	if _, err := os.Stat(socket); !errors.Is(err, fs.ErrNotExist) {
		t.Error("listen() opened the CSI socket before the registration directory was ready")
	}
}
