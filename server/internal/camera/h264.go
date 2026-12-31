package camera

import "bytes"

// accessUnit is one encoded frame: its NAL units, without start codes.
type accessUnit struct {
	nals [][]byte
	key  bool
}

// splitter cuts an H.264 byte stream into access units. A unit is returned
// as soon as the next one starts, one frame later.
type splitter struct {
	buf    []byte
	inNAL  bool
	cur    accessUnit
	hasVCL bool
}

var startCode = []byte{0, 0, 1}

func (s *splitter) push(data []byte) []accessUnit {
	var out []accessUnit
	s.buf = append(s.buf, data...)
	for {
		i := bytes.Index(s.buf, startCode)
		if i < 0 {
			// The start of a unit is enough to tell that it begins a new frame.
			if s.inNAL && len(s.buf) > 1 && s.starts(s.buf) {
				out = append(out, s.finish())
			}
			return out
		}
		if s.inNAL {
			// Zero bytes before a start code belong to it, not to the unit.
			if n := bytes.TrimRight(s.buf[:i], "\x00"); len(n) > 0 {
				if s.starts(n) {
					out = append(out, s.finish())
				}
				s.add(bytes.Clone(n))
			}
		}
		s.inNAL = true
		s.buf = append(s.buf[:0], s.buf[i+3:]...)
	}
}

// starts reports whether a NAL unit that begins with n belongs to the next
// access unit (ITU-T H.264 7.4.1.2.3).
func (s *splitter) starts(n []byte) bool {
	if !s.hasVCL {
		return false
	}
	switch typ := n[0] & 0x1F; typ {
	case 1, 5:
		return len(n) > 1 && n[1]&0x80 != 0 // first_mb_in_slice is 0
	default:
		return typ >= 6 && typ <= 9
	}
}

func (s *splitter) finish() accessUnit {
	au := s.cur
	s.cur, s.hasVCL = accessUnit{}, false
	return au
}

func (s *splitter) add(n []byte) {
	switch n[0] & 0x1F {
	case 9: // access unit delimiter
		return
	case 5:
		s.cur.key, s.hasVCL = true, true
	case 1:
		s.hasVCL = true
	}
	s.cur.nals = append(s.cur.nals, n)
}

// params returns the access unit's SPS and PPS, if it has them.
func (a accessUnit) params() (sps, pps []byte) {
	for _, n := range a.nals {
		switch n[0] & 0x1F {
		case 7:
			sps = n
		case 8:
			pps = n
		}
	}
	return sps, pps
}
