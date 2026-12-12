package media

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// box builds an MP4 box of the given type around what's inside it.
func box(typ string, inside ...[]byte) []byte {
	body := bytes.Join(inside, nil)
	b := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(b, typ...), body...)
}

// track builds a track of the given handler ("vide", "soun") whose first sample entry has the
// given type.
func track(handler, fourcc string) []byte {
	hdlr := box("hdlr", make([]byte, 8), []byte(handler), make([]byte, 12))
	stsd := box("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, box(fourcc, make([]byte, 78)))
	return box("trak", box("tkhd", make([]byte, 84)),
		box("mdia", box("mdhd", make([]byte, 24)), hdlr, box("minf", box("vmhd", make([]byte, 12)), box("stbl", stsd))))
}

var ftyp = box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2mp41"))

// mp4 builds the smallest file videoCodec can read: a header first, as the sites serve it, whose
// one track is video in the given codec.
func mp4(fourcc string) []byte {
	return bytes.Join([][]byte{ftyp, box("moov", box("mvhd", make([]byte, 100)), track("vide", fourcc)), box("mdat", []byte("frames"))}, nil)
}

func TestVideoCodec(t *testing.T) {
	// A box whose size is written in 64 bits after its type.
	wide := func(typ string, inside []byte) []byte {
		b := append([]byte{0, 0, 0, 1}, typ...)
		b = binary.BigEndian.AppendUint64(b, uint64(16+len(inside)))
		return append(b, inside...)
	}
	// A box that says it runs to the end of the file.
	toEnd := func(typ string, inside []byte) []byte {
		return append(append([]byte{0, 0, 0, 0}, typ...), inside...)
	}
	// A box whose size field holds n, whatever is in it.
	sized := func(n uint32, typ string, inside []byte) []byte {
		return append(append(binary.BigEndian.AppendUint32(nil, n), typ...), inside...)
	}
	moov := func(tracks ...[]byte) []byte {
		return box("moov", append([][]byte{box("mvhd", make([]byte, 100))}, tracks...)...)
	}
	video, sound := track("vide", "hvc1"), track("soun", "mp4a")
	whole := mp4("avc1")
	header := whole[:len(whole)-len(box("mdat", []byte("frames")))] // ftyp and moov

	tests := []struct {
		name string
		data []byte
		want string // "": the file doesn't say
	}{
		{"H.264", mp4("avc1"), "avc1"},
		{"H.264 with its parameters in the stream", mp4("avc3"), "avc3"},
		{"HEVC", mp4("hvc1"), "hvc1"},
		{"HEVC with its parameters in the stream", mp4("hev1"), "hev1"},
		{"VP9", mp4("vp09"), "vp09"},
		{"AV1", mp4("av01"), "av01"},
		{"the sound track first", bytes.Join([][]byte{ftyp, moov(sound, video)}, nil), "hvc1"},
		{"two video tracks", bytes.Join([][]byte{ftyp, moov(track("vide", "av01"), video)}, nil), "av01"},
		{"the header after the frames", bytes.Join([][]byte{ftyp, box("mdat", make([]byte, 1000)), moov(video)}, nil), "hvc1"},
		{"frames in a box with a 64-bit size", bytes.Join([][]byte{ftyp, wide("mdat", make([]byte, 1000)), moov(video)}, nil), "hvc1"},
		{"a header with a 64-bit size", bytes.Join([][]byte{ftyp, wide("moov", video)}, nil), "hvc1"},
		{"a header that runs to the end", bytes.Join([][]byte{ftyp, toEnd("moov", video)}, nil), "hvc1"},
		{"a file in fragments", bytes.Join([][]byte{ftyp, moov(video), box("sidx", make([]byte, 32)), box("moof", make([]byte, 64)), box("mdat", []byte("frames"))}, nil), "hvc1"},

		{"nothing", nil, ""},
		{"not an MP4", []byte("the whole video"), ""},
		{"zeros", make([]byte, 4096), ""},
		{"no header", bytes.Join([][]byte{ftyp, box("mdat", []byte("frames"))}, nil), ""},
		{"frames that run to the end before any header", bytes.Join([][]byte{ftyp, toEnd("mdat", moov(video))}, nil), ""},
		{"sound alone", bytes.Join([][]byte{ftyp, moov(sound)}, nil), ""},
		{"a header without tracks", bytes.Join([][]byte{ftyp, moov()}, nil), ""},
		{"cut in the header", header[:len(header)-1], ""},
		{"cut in the first box", ftyp[:6], ""},
		{"a box smaller than its own start", bytes.Join([][]byte{sized(7, "free", nil), moov(video)}, nil), ""},
		{"a box bigger than the file", bytes.Join([][]byte{sized(1<<31, "free", nil), moov(video)}, nil), ""},
		{"a 64-bit size smaller than its own start", bytes.Join([][]byte{append([]byte{0, 0, 0, 1, 'f', 'r', 'e', 'e'}, make([]byte, 8)...), moov(video)}, nil), ""},
		{"a 64-bit size cut short", []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v', 0, 0}, ""},
		{"a 64-bit size past everything", append([]byte{0, 0, 0, 1, 'm', 'o', 'o', 'v'}, bytes.Repeat([]byte{0xff}, 8)...), ""},
		{"a handler cut short", box("moov", box("trak", box("mdia", box("hdlr", make([]byte, 8), []byte("vid"))))), ""},
		{"a video track that names no codec", box("moov", box("trak", box("mdia",
			box("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 12)),
			box("minf", box("stbl", box("stsd", make([]byte, 8))))))), ""},
		{"a video track without its tables", box("moov", box("trak", box("mdia",
			box("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 12)), box("minf")))), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := videoCodec(tt.data)
			if got != tt.want || ok != (tt.want != "") {
				t.Errorf("videoCodec = %q, %v; want %q", got, ok, tt.want)
			}
		})
	}
	for codec, want := range map[string]bool{"avc1": true, "avc3": true, "hvc1": false, "hev1": false, "vp09": false, "av01": false, "mp4v": false} {
		if got := isH264(codec); got != want {
			t.Errorf("isH264(%q) = %v, want %v", codec, got, want)
		}
	}
}

// FuzzVideoCodec runs its seeds under go test: whatever the bytes, the walk ends, never reads past
// them, and says either a four-byte type or nothing.
func FuzzVideoCodec(f *testing.F) {
	whole := mp4("avc1")
	for _, seed := range [][]byte{
		nil, whole, whole[:len(whole)/2], whole[4:], mp4("av01"), []byte("the whole video"), make([]byte, 64),
		box("moov", track("soun", "mp4a"), track("vide", "vp09")),
		{0, 0, 0, 1, 'm', 'o', 'o', 'v', 0, 0, 0, 0, 0, 0, 0, 16},
		{0, 0, 0, 0, 'm', 'o', 'o', 'v', 0, 0, 0, 0, 't', 'r', 'a', 'k'},
		bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, 100),
		bytes.Repeat([]byte{0xff}, 64),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		fourcc, ok := videoCodec(data)
		if ok && len(fourcc) != 4 || !ok && fourcc != "" {
			t.Errorf("videoCodec = %q, %v", fourcc, ok)
		}
	})
}
