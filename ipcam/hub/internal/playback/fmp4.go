package playback

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// The walk of a recording (§4.2): an init (ftyp, moov), then one moof and
// one mdat per part, with free boxes as padding. It keeps the bounds of the
// diag benches' walk (cmd/ipcam-hub/diag_fmp4.go) and of MI9's reader: at
// most maxPartSamples samples in a moof, a trun's entries must fit its box
// and a traf has one trun, so that a corrupt file never allocates more
// than its size.

// Init is a recording's init: where it ends, its video track and that
// track's sample entry, and every track's timescale.
type Init struct {
	End       int64  // the end of the moov: the first part, or padding, starts here
	Video     uint32 // the video track's ID
	Codec     string // "h264" or "h265"
	Entry     string // the video sample entry: "avc1", "avc3", "hvc1" or "hev1"
	Timescale uint32 // the video track's
	// Timescales are every track's, by ID.
	Timescales map[uint32]uint32
	defaults   map[uint32]sampleDefaults
}

// Sample is one sample of a part: its track, its decode time and duration
// in its track's timescale, its composition offset, where its bytes lie
// and whether it is a sync sample.
type Sample struct {
	Track     uint32
	Time      uint64
	Duration  uint32
	CTO       int32
	Off, Size int64
	Sync      bool
}

// Part is one part of a recording: from its moof to the end of its mdat,
// and its samples, each track's in decode order.
type Part struct {
	Off, Size int64
	Samples   []Sample
}

// sampleDefaults are a track's default sample duration, size and flags,
// from its trex, and a fragment's from its tfhd.
type sampleDefaults struct{ duration, size, flags uint32 }

// maxBody bounds a moov or a moof read whole: they are a few KB.
const maxBody = 16 << 20

// maxPartSamples bounds the samples of a moof: a 1-s part holds tens.
const maxPartSamples = 1 << 20

// ReadInit reads the init of the recording whose bytes are the size bytes
// of r.
func ReadInit(r io.ReaderAt, size int64) (*Init, error) {
	ftyp, err := ReadFMP4Box(r, 0, size)
	if err != nil {
		return nil, err
	}
	moov, err := ReadFMP4Box(r, ftyp.End(), size)
	if err != nil {
		return nil, err
	}
	if ftyp.Type != "ftyp" || moov.Type != "moov" {
		return nil, fmt.Errorf("%w: it starts with %q and %q", ErrNotFMP4, ftyp.Type, moov.Type)
	}
	body, err := readBody(r, moov)
	if err != nil {
		return nil, err
	}
	in := &Init{End: moov.End(), Timescales: map[uint32]uint32{}, defaults: map[uint32]sampleDefaults{}}
	err = eachChild(body, func(typ string, b []byte) error {
		switch typ {
		case "trak":
			t, err := readTrak(b)
			if err != nil {
				return err
			}
			in.Timescales[t.id] = t.scale
			if t.video && in.Video == 0 {
				switch t.entry {
				case "avc1", "avc3":
					in.Codec = "h264"
				case "hvc1", "hev1":
					in.Codec = "h265"
				default:
					return nil
				}
				in.Video, in.Timescale, in.Entry = t.id, t.scale, t.entry
			}
		case "mvex":
			return eachChild(b, func(typ string, b []byte) error {
				if typ == "trex" {
					if len(b) < 24 {
						return ErrNotFMP4
					}
					in.defaults[binary.BigEndian.Uint32(b[4:])] = sampleDefaults{binary.BigEndian.Uint32(b[12:]), binary.BigEndian.Uint32(b[16:]), binary.BigEndian.Uint32(b[20:])}
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if in.Video == 0 || in.Timescale == 0 {
		return nil, fmt.Errorf("%w: no H.264 or H.265 track", ErrNotFMP4)
	}
	return in, nil
}

// EachPart calls visit with each whole part in the size bytes of r, from
// the init's end, in order, until visit returns false. A box that ends past
// size, the torn tail of an open segment, ends the walk with an error that
// wraps ErrPastEnd, after the whole parts before it.
func (in *Init) EachPart(r io.ReaderAt, size int64, visit func(Part) bool) error {
	for pos := in.End; pos < size; {
		b, err := ReadFMP4Box(r, pos, size)
		if err != nil {
			return err
		}
		pos = b.End()
		switch b.Type {
		case "free", "skip":
			continue
		case "moof":
		default:
			return fmt.Errorf("%w: a %q box where a part should start, at %d", ErrNotFMP4, b.Type, b.Off)
		}
		mdat, err := ReadFMP4Box(r, b.End(), size)
		if err != nil {
			return err
		}
		if mdat.Type != "mdat" {
			return fmt.Errorf("%w: a moof without its mdat, at %d", ErrNotFMP4, b.Off)
		}
		pos = mdat.End()
		body, err := readBody(r, b)
		if err != nil {
			return err
		}
		p := Part{Off: b.Off, Size: mdat.End() - b.Off}
		err = eachChild(body, func(typ string, traf []byte) error {
			if typ != "traf" {
				return nil
			}
			var err error
			p.Samples, err = in.readTraf(traf, b.Off, min(maxPartSamples, mdat.Size-mdat.Hdr), p.Samples)
			return err
		})
		if err != nil {
			return err
		}
		for _, s := range p.Samples {
			// Checked without an overflow: a corrupt base data offset can
			// put a sample anywhere.
			if s.Off < mdat.Off || s.Size > mdat.Size || s.Off-mdat.Off > mdat.Size-s.Size {
				return fmt.Errorf("%w: a sample outside its mdat, at the moof at %d", ErrNotFMP4, b.Off)
			}
		}
		if !visit(p) {
			return nil
		}
	}
	return nil
}

// readBody reads a whole box, without its header.
func readBody(r io.ReaderAt, b Box) ([]byte, error) {
	if b.Size-b.Hdr > maxBody {
		return nil, fmt.Errorf("%w: a %q box of %d bytes", ErrNotFMP4, b.Type, b.Size)
	}
	body := make([]byte, b.Size-b.Hdr)
	if err := ReadFullAt(r, body, b.Off+b.Hdr); err != nil {
		return nil, err
	}
	return body, nil
}

// eachChild calls f with the type and body of each box in data.
func eachChild(data []byte, f func(typ string, body []byte) error) error {
	for len(data) > 0 {
		if len(data) < 8 {
			return ErrNotFMP4
		}
		size := binary.BigEndian.Uint32(data)
		if size < 8 || uint64(size) > uint64(len(data)) {
			return ErrNotFMP4
		}
		if err := f(string(data[4:8]), data[8:size]); err != nil {
			return err
		}
		data = data[size:]
	}
	return nil
}

// trak is what the walk reads of a trak: its track ID (tkhd), its timescale
// (mdhd), whether it is video (hdlr "vide") and its first sample entry.
type trak struct {
	id, scale uint32
	video     bool
	entry     string
}

func readTrak(b []byte) (trak, error) {
	var t trak
	// The tkhd's and the mdhd's field is after a version, flags and two
	// times: 4 bytes each in version 0, the times 8 bytes in version 1.
	field := func(b []byte) (uint32, error) {
		at := 12
		if len(b) > 0 && b[0] == 1 {
			at = 20
		}
		if len(b) < at+4 {
			return 0, ErrNotFMP4
		}
		return binary.BigEndian.Uint32(b[at:]), nil
	}
	err := eachChild(b, func(typ string, b []byte) error {
		var err error
		switch typ {
		case "tkhd":
			t.id, err = field(b)
		case "mdia":
			err = eachChild(b, func(typ string, b []byte) error {
				var err error
				switch typ {
				case "mdhd":
					t.scale, err = field(b)
				case "hdlr": // version and flags, pre_defined, then the handler type
					if len(b) < 12 {
						return ErrNotFMP4
					}
					t.video = string(b[8:12]) == "vide"
				case "minf":
					t.entry = sampleEntry(b)
				}
				return err
			})
		}
		return err
	})
	return t, err
}

// sampleEntry is the type of a minf's first sample entry, or "".
func sampleEntry(minf []byte) string {
	entry := ""
	_ = eachChild(minf, func(typ string, b []byte) error {
		if typ != "stbl" {
			return nil
		}
		return eachChild(b, func(typ string, b []byte) error {
			if typ == "stsd" && len(b) >= 16 && entry == "" { // version, flags, the entry count, then the first entry's header
				entry = string(b[12:16])
			}
			return nil
		})
	})
	return entry
}

// The tfhd and trun flags that the walk reads.
const (
	tfhdBaseDataOffset = 0x01
	tfhdDescription    = 0x02
	tfhdDuration       = 0x08
	tfhdSize           = 0x10
	tfhdFlags          = 0x20
	trunDataOffset     = 0x001
	trunFirstFlags     = 0x004
	trunDuration       = 0x100
	trunSize           = 0x200
	trunFlags          = 0x400
	trunCTO            = 0x800
	nonSyncSample      = 0x10000
)

// errSecondTrun is a traf with two truns: MediaMTX writes one.
var errSecondTrun = errors.New("a second trun in a traf")

// readTraf appends a traf's samples to samples; moof is where its moof
// starts, and limit the most samples its part can hold: one per byte of
// its mdat, at most maxPartSamples.
func (in *Init) readTraf(traf []byte, moof, limit int64, samples []Sample) ([]Sample, error) {
	var d sampleDefaults
	var track uint32
	base := moof
	var start uint64
	trun := false
	err := eachChild(traf, func(typ string, b []byte) error {
		switch typ {
		case "tfhd":
			if len(b) < 8 {
				return ErrNotFMP4
			}
			flags := binary.BigEndian.Uint32(b) & 0xffffff
			track = binary.BigEndian.Uint32(b[4:])
			d = in.defaults[track]
			at := 8
			for _, f := range []struct {
				flag uint32
				n    int
				set  func([]byte)
			}{
				{tfhdBaseDataOffset, 8, func(v []byte) { base = int64(binary.BigEndian.Uint64(v)) }}, //nolint:gosec // an offset in the file, checked by EachPart
				{tfhdDescription, 4, func([]byte) {}},
				{tfhdDuration, 4, func(v []byte) { d.duration = binary.BigEndian.Uint32(v) }},
				{tfhdSize, 4, func(v []byte) { d.size = binary.BigEndian.Uint32(v) }},
				{tfhdFlags, 4, func(v []byte) { d.flags = binary.BigEndian.Uint32(v) }},
			} {
				if flags&f.flag != 0 {
					if len(b) < at+f.n {
						return ErrNotFMP4
					}
					f.set(b[at : at+f.n])
					at += f.n
				}
			}
		case "tfdt":
			switch {
			case len(b) >= 12 && b[0] == 1:
				start = binary.BigEndian.Uint64(b[4:])
			case len(b) >= 8 && b[0] == 0:
				start = uint64(binary.BigEndian.Uint32(b[4:]))
			default:
				return ErrNotFMP4
			}
		case "trun":
			if track == 0 {
				return fmt.Errorf("%w: a trun before its tfhd, at the moof at %d", ErrNotFMP4, moof)
			}
			if trun {
				return fmt.Errorf("%w: %w, at the moof at %d", ErrNotFMP4, errSecondTrun, moof)
			}
			trun = true
			var err error
			samples, err = readTrun(b, track, base, start, d, limit, samples)
			return err
		}
		return nil
	})
	return samples, err
}

// readTrun appends a trun's samples of track, which start at decode time
// start, their data at base plus the trun's data offset. A count that
// takes the part past limit samples, or that the box cannot hold, is
// refused before anything is allocated.
func readTrun(b []byte, track uint32, base int64, start uint64, d sampleDefaults, limit int64, samples []Sample) ([]Sample, error) {
	if len(b) < 8 {
		return nil, ErrNotFMP4
	}
	flags := binary.BigEndian.Uint32(b) & 0xffffff
	n := binary.BigEndian.Uint32(b[4:])
	if int64(n)+int64(len(samples)) > limit {
		return nil, fmt.Errorf("%w: a part of more than %d samples", ErrNotFMP4, limit)
	}
	count, at := int(n), 8
	if flags&trunDataOffset == 0 {
		return nil, fmt.Errorf("%w: a trun without a data offset", ErrNotFMP4)
	}
	if len(b) < at+4 {
		return nil, ErrNotFMP4
	}
	off := base + int64(int32(binary.BigEndian.Uint32(b[at:]))) //nolint:gosec // a signed offset by the spec
	at += 4
	first, firstFlags := d.flags, false
	if flags&trunFirstFlags != 0 {
		if len(b) < at+4 {
			return nil, ErrNotFMP4
		}
		first, firstFlags = binary.BigEndian.Uint32(b[at:]), true
		at += 4
	}
	entry := 0
	for _, f := range []uint32{trunDuration, trunSize, trunFlags, trunCTO} {
		if flags&f != 0 {
			entry += 4
		}
	}
	if entry > 0 && count > (len(b)-at)/entry {
		return nil, fmt.Errorf("%w: a trun of %d samples in %d bytes", ErrNotFMP4, count, len(b))
	}
	t := start
	for i := range count {
		e := b[at+i*entry:]
		s := Sample{Track: track, Time: t, Duration: d.duration, Off: off, Size: int64(d.size)}
		sampleFlags := d.flags
		if i == 0 && firstFlags {
			sampleFlags = first
		}
		if flags&trunDuration != 0 {
			s.Duration, e = binary.BigEndian.Uint32(e), e[4:]
		}
		if flags&trunSize != 0 {
			s.Size, e = int64(binary.BigEndian.Uint32(e)), e[4:]
		}
		if flags&trunFlags != 0 {
			sampleFlags, e = binary.BigEndian.Uint32(e), e[4:]
		}
		if flags&trunCTO != 0 {
			s.CTO = int32(binary.BigEndian.Uint32(e)) //nolint:gosec // signed in version 1, and small in version 0
		}
		s.Sync = sampleFlags&nonSyncSample == 0
		samples = append(samples, s)
		t += uint64(s.Duration)
		off += s.Size
	}
	return samples, nil
}
