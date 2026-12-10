package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Native directory cookies resume enumeration without reopening every prior
// claim. They are valid for the same directory, not an immutable snapshot.
// The separate live phase preserves active-first discovery without inspecting
// historical status files before the first usable page.
type runtimeDirectoryCursor struct {
	Device   uint64 `json:"d,omitempty"`
	Inode    uint64 `json:"i,omitempty"`
	Offset   int64  `json:"o,omitempty"`
	ChangeNS int64  `json:"c,omitempty"`
}
type runtimeCursor struct {
	Phase            string                 `json:"p"`
	Directory        runtimeDirectoryCursor `json:"dir"`
	LiveDirectory    runtimeDirectoryCursor `json:"live_dir"`
	ClaimsIncomplete bool                   `json:"claims_incomplete,omitempty"`
	Membership       string                 `json:"m,omitempty"`
	SessionAfter     string                 `json:"session_after,omitempty"`
	Drift            bool                   `json:"drift,omitempty"`
	Partial          bool                   `json:"partial,omitempty"`
}

func runtimePagePrefix(req Request, workspace string) string {
	return fmt.Sprintf("v2.%x.", sha256.Sum256([]byte(req.PrincipalID+"\x00"+req.PrincipalClass+"\x00"+workspace+"\x00"+req.Kind)))
}
func runtimePageCursor(prefix string, cursor runtimeCursor) string {
	raw, _ := json.Marshal(cursor)
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}
func runtimePageAfter(prefix, cursor string) (runtimeCursor, error) {
	if cursor == "" {
		return runtimeCursor{Phase: "live"}, nil
	}
	if !strings.HasPrefix(cursor, prefix) {
		return runtimeCursor{}, errors.New("runtime cursor does not match principal, workspace or kind")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(cursor, prefix))
	var result runtimeCursor
	if err != nil || len(raw) > 8192 || json.Unmarshal(raw, &result) != nil ||
		(result.Phase != "live" && result.Phase != "terminal" && result.Phase != "history" && result.Phase != "session") ||
		result.Directory.Offset < 0 || (result.Directory.Offset != 0 && result.Directory.Inode == 0) {
		return runtimeCursor{}, errors.New("invalid runtime page cursor")
	}
	return result, nil
}
func runtimeMembership(ids []string, observed bool) string {
	if !observed {
		return "unknown"
	}
	ordered := append([]string(nil), ids...)
	sort.Strings(ordered)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(ordered, "\x00"))))
}

var errRuntimePageFull = errors.New("runtime page complete")
var errRuntimeDirectoryChanged = errors.New("runtime inventory directory replaced; restart observation")

// getdents exposes the per-record next cookie, unlike os.File.ReadDir's
// internal read-ahead. Advance only after processing a consumed record.
// The supported Linux architectures use the native unix.Dirent layout.
func scanRuntimeDirectory(ctx context.Context, dir string, cursor *runtimeDirectoryCursor, onChange func(), consume func(string) error) (done, changed bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		if cursor.Inode != 0 {
			return false, true, errRuntimeDirectoryChanged
		}
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, false, err
	}
	if st.Uid != uint32(unix.Geteuid()) || st.Mode&0022 != 0 {
		return false, false, errors.New("runtime inventory directory ownership or mode is unsafe")
	}
	device, inode, change := uint64(st.Dev), uint64(st.Ino), st.Ctim.Nano()
	if cursor.Inode != 0 {
		if cursor.Device != device || cursor.Inode != inode {
			return false, true, errRuntimeDirectoryChanged
		}
		changed = cursor.ChangeNS != change
		if changed {
			onChange()
		}
	}
	cursor.Device, cursor.Inode, cursor.ChangeNS = device, inode, change
	if _, err := unix.Seek(fd, cursor.Offset, 0); err != nil {
		return false, changed, fmt.Errorf("resume runtime directory: %w", err)
	}
	buf := make([]byte, 32<<10)
	const nameOffset = int(unsafe.Offsetof(unix.Dirent{}.Name))
	const reclenOffset = int(unsafe.Offsetof(unix.Dirent{}.Reclen))
	const cookieOffset = int(unsafe.Offsetof(unix.Dirent{}.Off))
	const typeOffset = int(unsafe.Offsetof(unix.Dirent{}.Type))
	for {
		if err := ctx.Err(); err != nil {
			return false, changed, err
		}
		n, err := unix.Getdents(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, changed, err
		}
		if n == 0 {
			var after unix.Stat_t
			if err := unix.Fstat(fd, &after); err != nil {
				return false, changed, err
			}
			if after.Ctim.Nano() != change {
				changed = true
				onChange()
			}
			return true, changed, nil
		}
		for entries := buf[:n]; len(entries) > 0; {
			if err := ctx.Err(); err != nil {
				return false, changed, err
			}
			if len(entries) < nameOffset+1 {
				return false, changed, errors.New("short native directory record")
			}
			size := int(binary.NativeEndian.Uint16(entries[reclenOffset:]))
			if size < nameOffset+1 || size > len(entries) {
				return false, changed, errors.New("invalid native directory record size")
			}
			record := entries[:size]
			entries = entries[size:]
			next := int64(binary.NativeEndian.Uint64(record[cookieOffset:]))
			nameEnd := bytes.IndexByte(record[nameOffset:], 0)
			if next < 0 || next == cursor.Offset || nameEnd < 0 {
				return false, changed, errors.New("invalid native directory continuation")
			}
			name := string(record[nameOffset : nameOffset+nameEnd])
			if name != "." && name != ".." && record[typeOffset] != unix.DT_DIR && strings.HasSuffix(name, ".json") && filepath.Base(name) == name {
				if err := consume(name); err != nil {
					return false, changed, err
				}
			}
			cursor.Offset = next
		}
	}
}

type runtimePage struct {
	limit, budget, used int
	entries             []RuntimeEntry
}

func (p *runtimePage) offer(e RuntimeEntry) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(p.entries) >= p.limit || (len(p.entries) > 0 && p.used+len(raw)+1 > p.budget) {
		return errRuntimePageFull
	}
	p.entries = append(p.entries, e)
	p.used += len(raw) + 1
	return nil
}
func (p *runtimePage) finish(resp *Response) {
	sort.SliceStable(p.entries, func(i, j int) bool {
		a, b := p.entries[i], p.entries[j]
		if runtimeRank(a.Status) != runtimeRank(b.Status) {
			return runtimeRank(a.Status) < runtimeRank(b.Status)
		}
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt > b.CreatedAt
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID > b.ID
	})
	resp.RuntimeEntries = p.entries
}
