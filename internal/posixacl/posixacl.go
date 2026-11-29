//go:build linux

package posixacl

import (
	"context"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

type Tag uint16

const (
	TagUserObj  Tag = 0x01
	TagUser     Tag = 0x02
	TagGroupObj Tag = 0x04
	TagGroup    Tag = 0x08
	TagMask     Tag = 0x10
	TagOther    Tag = 0x20
)

type Entry struct {
	Tag  Tag
	Perm uint16
	ID   uint32
}

const (
	Version     uint32 = 0x0002
	MaxBuffer          = 4096
	MaxEntries         = 32
	UndefinedID uint32 = 0xFFFFFFFF
)

const (
	PermRead    uint16 = 0x04
	PermWrite   uint16 = 0x02
	PermExecute uint16 = 0x01
	PermAll     uint16 = PermRead | PermWrite | PermExecute
)

var (
	ErrMalformed   = errors.New("posixacl: malformed")
	ErrUnsupported = errors.New("posixacl: unsupported")
	ErrProbe       = errors.New("posixacl: probe failed")
)

type Attr uint8

const (
	Access Attr = iota + 1
	Default
)

const (
	accessXattrName  = "system.posix_acl_access"
	defaultXattrName = "system.posix_acl_default"

	maximumEINTRRetries = 128
)

type Ops struct {
	Fgetxattr func(fd int, attr string, dest []byte) (int, error)
	Geteuid   func() int
	Fstat     func(fd int) (Mode uint32, err error)
}

func DefaultOps() Ops {
	return Ops{
		Fgetxattr: unix.Fgetxattr,
		Geteuid:   unix.Geteuid,
		Fstat: func(fd int) (uint32, error) {
			var stat unix.Stat_t
			if err := unix.Fstat(fd, &stat); err != nil {
				return 0, err
			}
			return stat.Mode, nil
		},
	}
}

func (attr Attr) xattrName() (string, bool) {
	switch attr {
	case Access:
		return accessXattrName, true
	case Default:
		return defaultXattrName, true
	default:
		return "", false
	}
}

// Read performs a bounded descriptor-relative ACL probe. Absence is reported as
// present=false with a nil error; every probe, boundedness or parse failure is
// returned as one of ErrUnsupported, ErrProbe or ErrMalformed with its cause
// preserved for the caller's error chain.
func Read(ctx context.Context, ops Ops, fd int, attr Attr) ([]Entry, bool, error) {
	if ctx == nil || ops.Fgetxattr == nil {
		return nil, false, ErrProbe
	}
	name, ok := attr.xattrName()
	if !ok {
		return nil, false, ErrProbe
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	buffer := make([]byte, MaxBuffer)
	for attempt := 0; attempt < maximumEINTRRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		n, err := ops.Fgetxattr(fd, name, buffer)
		if err == nil {
			if n <= 0 {
				return nil, false, ErrMalformed
			}
			if n > MaxBuffer {
				return nil, false, errors.Join(ErrUnsupported, unix.ERANGE)
			}
			entries, parseErr := Parse(buffer[:n])
			if parseErr != nil {
				return nil, false, parseErr
			}
			return entries, true, nil
		}
		if errors.Is(err, unix.ENODATA) {
			return nil, false, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ERANGE) || errors.Is(err, unix.ENOTSUP) {
			return nil, false, errors.Join(ErrUnsupported, err)
		}
		return nil, false, errors.Join(ErrProbe, err)
	}
	return nil, false, errors.Join(ErrProbe, unix.EINTR)
}

func Parse(data []byte) ([]Entry, error) {
	if len(data) < 4 {
		return nil, ErrMalformed
	}
	version := binary.LittleEndian.Uint32(data[:4])
	if version != Version {
		return nil, ErrMalformed
	}
	entryBytes := data[4:]
	if len(entryBytes)%8 != 0 {
		return nil, ErrMalformed
	}
	numEntries := len(entryBytes) / 8
	if numEntries < 3 || numEntries > MaxEntries {
		return nil, ErrMalformed
	}
	entries := make([]Entry, 0, numEntries)
	var (
		userObjCount  int
		groupObjCount int
		otherCount    int
		maskCount     int
		hasNamedUser  bool
		hasNamedGroup bool
	)
	seenUsers := make(map[uint32]bool, numEntries)
	seenGroups := make(map[uint32]bool, numEntries)

	for i := 0; i < numEntries; i++ {
		offset := i * 8
		tag := Tag(binary.LittleEndian.Uint16(entryBytes[offset : offset+2]))
		perm := binary.LittleEndian.Uint16(entryBytes[offset+2 : offset+4])
		id := binary.LittleEndian.Uint32(entryBytes[offset+4 : offset+8])

		if perm&^PermAll != 0 {
			return nil, ErrMalformed
		}
		switch tag {
		case TagUserObj:
			userObjCount++
			if id != UndefinedID {
				return nil, ErrMalformed
			}
		case TagUser:
			hasNamedUser = true
			if id == UndefinedID {
				return nil, ErrMalformed
			}
			if seenUsers[id] {
				return nil, ErrMalformed
			}
			seenUsers[id] = true
		case TagGroupObj:
			groupObjCount++
			if id != UndefinedID {
				return nil, ErrMalformed
			}
		case TagGroup:
			hasNamedGroup = true
			if id == UndefinedID {
				return nil, ErrMalformed
			}
			if seenGroups[id] {
				return nil, ErrMalformed
			}
			seenGroups[id] = true
		case TagMask:
			maskCount++
			if id != UndefinedID {
				return nil, ErrMalformed
			}
		case TagOther:
			otherCount++
			if id != UndefinedID {
				return nil, ErrMalformed
			}
		default:
			return nil, ErrMalformed
		}
		entries = append(entries, Entry{Tag: tag, Perm: perm, ID: id})
	}
	if userObjCount != 1 || groupObjCount != 1 || otherCount != 1 {
		return nil, ErrMalformed
	}
	if maskCount > 1 {
		return nil, ErrMalformed
	}
	if (hasNamedUser || hasNamedGroup) && maskCount != 1 {
		return nil, ErrMalformed
	}
	return entries, nil
}
