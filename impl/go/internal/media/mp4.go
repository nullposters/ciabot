package media

import "encoding/binary"

// videoCodec reads the codec of an MP4's first video track from the file's own header: the type of
// its sample entry, like "avc1", "hvc1", "vp09" or "av01". Sites whose whole files come without a
// codec in yt-dlp's answer (Instagram, Facebook) serve more than H.264 under one name. ok is false
// when data isn't an MP4 that says: a file cut short, another container, a header without a video
// track.
func videoCodec(data []byte) (fourcc string, ok bool) {
	moov, ok := findBox(data, "moov")
	if !ok {
		return "", false
	}
	for {
		typ, trak, rest, ok := nextBox(moov)
		if !ok {
			return "", false
		}
		if typ == "trak" {
			if fourcc, ok := trackCodec(trak); ok {
				return fourcc, true
			}
		}
		moov = rest
	}
}

// trackCodec is the type of a track's first sample entry, if it's a video track.
func trackCodec(trak []byte) (string, bool) {
	mdia, ok := findBox(trak, "mdia")
	if !ok {
		return "", false
	}
	// hdlr: version and flags, four bytes of nothing, then the handler.
	if hdlr, ok := findBox(mdia, "hdlr"); !ok || len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
		return "", false
	}
	stsd := mdia
	for _, typ := range []string{"minf", "stbl", "stsd"} {
		if stsd, ok = findBox(stsd, typ); !ok {
			return "", false
		}
	}
	// stsd: version and flags, the number of entries, then the first one's size and type.
	if len(stsd) < 16 {
		return "", false
	}
	return string(stsd[12:16]), true
}

// findBox returns what's inside the first box of the given type among the boxes in data.
func findBox(data []byte, want string) ([]byte, bool) {
	for {
		typ, inside, rest, ok := nextBox(data)
		if !ok {
			return nil, false
		}
		if typ == want {
			return inside, true
		}
		data = rest
	}
}

// nextBox reads the box data starts with: its type, what's inside it, and what follows it. A box
// begins with its size in 32 bits (1: the size follows the type in 64 bits; 0: it runs to the end)
// and its type. ok is false at the end, and for a size smaller than the box's own start or bigger
// than what's left: nothing after it can be trusted.
func nextBox(data []byte) (typ string, inside, rest []byte, ok bool) {
	if len(data) < 8 {
		return "", nil, nil, false
	}
	size, start := uint64(binary.BigEndian.Uint32(data)), uint64(8)
	switch size {
	case 0:
		size = uint64(len(data))
	case 1:
		if len(data) < 16 {
			return "", nil, nil, false
		}
		size, start = binary.BigEndian.Uint64(data[8:]), 16
	}
	if size < start || size > uint64(len(data)) {
		return "", nil, nil, false
	}
	return string(data[4:8]), data[start:size], data[size:], true
}
