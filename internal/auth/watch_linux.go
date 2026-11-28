package auth

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
)

// WatchTokenChanges observes token replacement and removal, including by the
// OAuth URI handler in a separate process. It never reads the token itself.
func (s *Store) WatchTokenChanges(changed func()) (stop func(), err error) {
	dir, name := filepath.Dir(s.path), []byte(filepath.Base(s.path))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "AniList token watcher")
	// The store atomically renames a complete token file into place.
	const changes = syscall.IN_MOVED_TO | syscall.IN_DELETE
	// shortcut: replacing the config directory needs a restart; watch its parent if hot replacement is supported.
	if _, err := syscall.InotifyAddWatch(fd, dir, changes); err != nil {
		_ = file.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		const headerSize = syscall.SizeofInotifyEvent
		var buffer [4096]byte
		for {
			n, err := file.Read(buffer[:])
			if err != nil {
				return
			}
			for events := buffer[:n]; len(events) >= headerSize; {
				mask := binary.NativeEndian.Uint32(events[4:8])
				length := binary.NativeEndian.Uint32(events[12:headerSize])
				if length > uint32(len(events)-headerSize) {
					break
				}
				size := headerSize + int(length)
				if mask&syscall.IN_Q_OVERFLOW != 0 || (mask&changes != 0 && bytes.Equal(bytes.TrimRight(events[headerSize:size], "\x00"), name)) {
					changed()
				}
				events = events[size:]
			}
		}
	}()
	return func() {
		_ = file.Close()
		<-done
	}, nil
}
