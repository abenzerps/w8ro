//go:build linux

package posixacl

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func makePayload(entries []Entry) []byte {
	buffer := new(bytes.Buffer)
	_ = binary.Write(buffer, binary.LittleEndian, Version)
	for _, entry := range entries {
		_ = binary.Write(buffer, binary.LittleEndian, uint16(entry.Tag))
		_ = binary.Write(buffer, binary.LittleEndian, entry.Perm)
		_ = binary.Write(buffer, binary.LittleEndian, entry.ID)
	}
	return buffer.Bytes()
}

func validEntries() []Entry {
	return []Entry{
		{Tag: TagUserObj, Perm: PermRead | PermWrite, ID: UndefinedID},
		{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
		{Tag: TagOther, Perm: 0, ID: UndefinedID},
	}
}

func TestParseRejectsMalformedPayloads(t *testing.T) {
	for name, data := range map[string][]byte{
		"short header":     {0x02, 0x00},
		"version mismatch": {0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06, 0x00, 0xff, 0xff, 0xff, 0xff},
		"length remainder": {0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06},
		"no entries":       makePayload(nil),
		"two entries": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
		}),
		"unknown tag": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: 0x99, Perm: 0, ID: UndefinedID},
		}),
		"invalid perm bits": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 0x08, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		"missing user obj": makePayload([]Entry{
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		"duplicate user obj": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		"duplicate other": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		"duplicate mask": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 0, ID: UndefinedID},
		}),
		"duplicate named user": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 0, ID: UndefinedID},
			{Tag: TagUser, Perm: 0, ID: 1001},
			{Tag: TagUser, Perm: 0, ID: 1001},
		}),
		"named user without mask": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
			{Tag: TagUser, Perm: 0, ID: 1001},
		}),
		"named user undefined id": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 0, ID: UndefinedID},
			{Tag: TagUser, Perm: 0, ID: UndefinedID},
		}),
		"user obj with qualifier": makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: 1000},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		"oversized entry count": func() []byte {
			entries := validEntries()
			entries = append(entries, Entry{Tag: TagMask, Perm: 0, ID: UndefinedID})
			for id := uint32(100); id < 130; id++ {
				entries = append(entries, Entry{Tag: TagUser, Perm: 0, ID: id})
			}
			return makePayload(entries)
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(data)
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("Parse() error = %v; want ErrMalformed", err)
			}
		})
	}
}

func TestParseAcceptsValidPayloads(t *testing.T) {
	t.Run("minimal", func(t *testing.T) {
		entries, err := Parse(makePayload(validEntries()))
		if err != nil || len(entries) != 3 {
			t.Fatalf("Parse() = %d entries, %v", len(entries), err)
		}
	})
	t.Run("extended", func(t *testing.T) {
		entries, err := Parse(makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagUser, Perm: 4, ID: 1000},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 4, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}))
		if err != nil || len(entries) != 5 {
			t.Fatalf("Parse() = %d entries, %v", len(entries), err)
		}
		if entries[1].ID != 1000 || entries[1].Perm != PermRead {
			t.Fatalf("named user entry = %+v", entries[1])
		}
	})
}

type fakeOps struct {
	calls   int
	results []struct {
		n   int
		err error
	}
	payload []byte
}

func (ops *fakeOps) fgetxattr(_ int, _ string, dest []byte) (int, error) {
	index := ops.calls
	ops.calls++
	if index < len(ops.results) {
		result := ops.results[index]
		if result.err == nil && result.n > 0 {
			copy(dest, ops.payload)
		}
		return result.n, result.err
	}
	if len(ops.payload) > 0 {
		copy(dest, ops.payload)
		return len(ops.payload), nil
	}
	return -1, unix.ENODATA
}

func newTestOps(fgetxattr func(int, string, []byte) (int, error)) Ops {
	base := DefaultOps()
	base.Fgetxattr = fgetxattr
	return base
}

func TestReadDispositions(t *testing.T) {
	ctx := context.Background()

	t.Run("absence", func(t *testing.T) {
		ops := &fakeOps{results: []struct {
			n   int
			err error
		}{{-1, unix.ENODATA}}}
		entries, present, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if err != nil || present || entries != nil {
			t.Fatalf("Read() = %v, %v, %v", entries, present, err)
		}
	})

	t.Run("valid payload", func(t *testing.T) {
		ops := &fakeOps{payload: makePayload(validEntries())}
		entries, present, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if err != nil || !present || len(entries) != 3 {
			t.Fatalf("Read() = %d entries, %v, %v", len(entries), present, err)
		}
	})

	t.Run("empty payload is malformed", func(t *testing.T) {
		ops := &fakeOps{results: []struct {
			n   int
			err error
		}{{0, nil}}}
		_, _, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if !errors.Is(err, ErrMalformed) {
			t.Fatalf("Read() error = %v; want ErrMalformed", err)
		}
	})

	t.Run("malformed payload", func(t *testing.T) {
		ops := &fakeOps{payload: []byte{0x01, 0x02, 0x03, 0x04, 0x05}}
		_, _, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if !errors.Is(err, ErrMalformed) {
			t.Fatalf("Read() error = %v; want ErrMalformed", err)
		}
	})

	t.Run("ERANGE is unsupported", func(t *testing.T) {
		ops := &fakeOps{results: []struct {
			n   int
			err error
		}{{-1, unix.ERANGE}}}
		_, _, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, unix.ERANGE) {
			t.Fatalf("Read() error = %v; want ErrUnsupported with ERANGE", err)
		}
	})

	t.Run("ENOTSUP is unsupported", func(t *testing.T) {
		ops := &fakeOps{results: []struct {
			n   int
			err error
		}{{-1, unix.ENOTSUP}}}
		_, _, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, unix.ENOTSUP) {
			t.Fatalf("Read() error = %v; want ErrUnsupported with ENOTSUP", err)
		}
	})

	t.Run("EIO is probe failure", func(t *testing.T) {
		ops := &fakeOps{results: []struct {
			n   int
			err error
		}{{-1, unix.EIO}}}
		_, _, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if !errors.Is(err, ErrProbe) || !errors.Is(err, unix.EIO) {
			t.Fatalf("Read() error = %v; want ErrProbe with EIO", err)
		}
	})

	t.Run("EINTR retries then succeeds", func(t *testing.T) {
		ops := &fakeOps{
			results: []struct {
				n   int
				err error
			}{
				{-1, unix.EINTR},
				{-1, unix.EINTR},
			},
			payload: makePayload(validEntries()),
		}
		entries, present, err := Read(ctx, newTestOps(ops.fgetxattr), 3, Access)
		if err != nil || !present || len(entries) != 3 {
			t.Fatalf("Read() = %d entries, %v, %v", len(entries), present, err)
		}
		if ops.calls != 3 {
			t.Fatalf("fgetxattr calls = %d; want 3", ops.calls)
		}
	})

	t.Run("EINTR exhaustion is bounded", func(t *testing.T) {
		alwaysEINTR := &alwaysEINTRFake{}
		_, _, err := Read(ctx, newTestOps(alwaysEINTR.fgetxattr), 3, Access)
		if !errors.Is(err, ErrProbe) || !errors.Is(err, unix.EINTR) {
			t.Fatalf("Read() error = %v; want ErrProbe with EINTR", err)
		}
		if alwaysEINTR.calls != maximumEINTRRetries {
			t.Fatalf("fgetxattr calls = %d; want %d", alwaysEINTR.calls, maximumEINTRRetries)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := Read(canceled, DefaultOps(), 3, Access)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Read() error = %v; want context.Canceled", err)
		}
	})

	t.Run("invalid attr", func(t *testing.T) {
		_, _, err := Read(ctx, DefaultOps(), 3, Attr(0))
		if !errors.Is(err, ErrProbe) {
			t.Fatalf("Read() error = %v; want ErrProbe", err)
		}
	})

	t.Run("nil fgetxattr", func(t *testing.T) {
		_, _, err := Read(ctx, Ops{}, 3, Access)
		if !errors.Is(err, ErrProbe) {
			t.Fatalf("Read() error = %v; want ErrProbe", err)
		}
	})
}

type alwaysEINTRFake struct {
	calls int
}

func (ops *alwaysEINTRFake) fgetxattr(_ int, _ string, _ []byte) (int, error) {
	ops.calls++
	return -1, unix.EINTR
}

func FuzzParsePOSIXACL(f *testing.F) {
	seeds := [][]byte{
		makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		makePayload([]Entry{
			{Tag: TagUserObj, Perm: 6, ID: UndefinedID},
			{Tag: TagUser, Perm: 4, ID: 1000},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagMask, Perm: 4, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		makePayload([]Entry{
			{Tag: TagUserObj, Perm: 7, ID: UndefinedID},
			{Tag: TagGroupObj, Perm: 0, ID: UndefinedID},
			{Tag: TagGroup, Perm: 2, ID: 2000},
			{Tag: TagMask, Perm: 2, ID: UndefinedID},
			{Tag: TagOther, Perm: 0, ID: UndefinedID},
		}),
		{},
		{0x02, 0x00},
		{0x01, 0x00, 0x00, 0x00},
		{0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06},
		bytes.Repeat([]byte{0xff}, 32),
		bytes.Repeat([]byte{0x00}, 28),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		entries, err := Parse(data)
		if err != nil {
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("expected ErrMalformed on parse error, got: %v", err)
			}
			return
		}
		if len(entries) < 3 || len(entries) > MaxEntries {
			t.Fatalf("parsed entries count %d out of bounds", len(entries))
		}
		var userObj, groupObj, other int
		for _, entry := range entries {
			if entry.Perm&^PermAll != 0 {
				t.Fatalf("invalid perm bits: %o", entry.Perm)
			}
			switch entry.Tag {
			case TagUserObj:
				userObj++
			case TagGroupObj:
				groupObj++
			case TagOther:
				other++
			}
		}
		if userObj != 1 || groupObj != 1 || other != 1 {
			t.Fatalf("missing required tags: userObj=%d, groupObj=%d, other=%d", userObj, groupObj, other)
		}
	})
}
