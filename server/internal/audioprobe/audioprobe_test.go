package audioprobe

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func testWAV(seconds int) []byte {
	data := make([]byte, 44+8000*seconds)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 8000)
	binary.LittleEndian.PutUint32(data[28:], 8000)
	binary.LittleEndian.PutUint16(data[32:], 1)
	binary.LittleEndian.PutUint16(data[34:], 8)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(len(data)-44))
	for i := 44; i < len(data); i++ {
		data[i] = 128
	}
	return data
}

func cbrFrames(count int) []byte {
	// MPEG-1 Layer III, 128 kbps, 44.1 kHz, no padding: 417-byte frames.
	data := make([]byte, 417*count)
	for pos := 0; pos < len(data); pos += 417 {
		copy(data[pos:], []byte{0xff, 0xfb, 0x90, 0x00})
	}
	return data
}

func TestDurationParsers(t *testing.T) {
	wave := testWAV(180)
	flac := make([]byte, 42)
	copy(flac, "fLaC")
	flac[4], flac[7] = 0x80, 34
	binary.BigEndian.PutUint64(flac[18:26], uint64(44100)<<44|uint64(44100*180))
	mp4 := func(version byte) []byte {
		data := make([]byte, 148)
		binary.BigEndian.PutUint32(data[:4], 16)
		copy(data[4:8], "ftyp")
		binary.BigEndian.PutUint32(data[16:20], 128)
		copy(data[20:24], "mvhd")
		data[24] = version
		if version == 0 {
			binary.BigEndian.PutUint32(data[36:40], 1000)
			binary.BigEndian.PutUint32(data[40:44], 180000)
		} else {
			binary.BigEndian.PutUint32(data[44:48], 1000)
			binary.BigEndian.PutUint64(data[48:56], 180000)
		}
		return data
	}
	mp3 := cbrFrames(12)
	xing := bytes.Clone(mp3)
	copy(xing[36:], "Xing")
	binary.BigEndian.PutUint32(xing[40:], 3)
	frames := uint32(6891)
	binary.BigEndian.PutUint32(xing[44:], frames)
	binary.BigEndian.PutUint32(xing[48:], 2880000)
	for _, tc := range []struct {
		name string
		data []byte
		size int64
		want float64
	}{
		{"wav", wave, int64(len(wave)), 180},
		{"flac", flac, 10000000, 180},
		{"m4a v0", mp4(0), 4000000, 180},
		{"m4a v1", mp4(1), 4000000, 180},
		{"mp3 cbr", mp3, 2880000, 180},
		{"mp3 xing", xing, 2880000, float64(frames) * 1152 / 44100},
		{"truncated xing", xing, 500000, 0},
		{"truncated wav", wave[:16384], 500000, 0},
		{"unknown", []byte("ID3broken"), 5000000, 0},
		{"short flac", flac[:20], 10000000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Duration(tc.data, tc.size, 0); math.Abs(got-tc.want) > 0.001 {
				t.Fatalf("duration=%f want=%f", got, tc.want)
			}
		})
	}
}

func TestID3Size(t *testing.T) {
	tag := func(version, flags byte, size [4]byte) []byte {
		return append([]byte{'I', 'D', '3', version, 0, flags}, size[:]...)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want int64
	}{
		{"v3", tag(3, 0, [4]byte{0, 0, 2, 1}), 2*128 + 1 + 10},
		{"v4 footer", tag(4, 0x10, [4]byte{0, 0, 2, 1}), 2*128 + 1 + 20},
		{"v3 ignores footer flag", tag(3, 0x10, [4]byte{0, 0, 2, 1}), 2*128 + 1 + 10},
		{"not syncsafe", tag(3, 0, [4]byte{0, 0, 0x80, 1}), 0},
		{"no tag", []byte("RIFF....WAVE"), 0},
		{"short", []byte("ID3"), 0},
	} {
		if got := ID3Size(tc.data); got != tc.want {
			t.Errorf("%s: ID3Size = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// CBR 帧前有 ID3 标签时，可用长度要扣掉标签本身。
func TestMP3AfterID3(t *testing.T) {
	id3 := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 2, 1}, make([]byte, 257)...)
	data := append(id3, cbrFrames(12)...)
	if got := Duration(data, 2880000+int64(len(id3)), 0); math.Abs(got-180) > 0.001 {
		t.Fatalf("duration = %f, want 180", got)
	}
}

func TestMP3VBRIHeader(t *testing.T) {
	data := cbrFrames(4)
	copy(data[36:], "VBRI")
	binary.BigEndian.PutUint32(data[46:], 1000000) // stream bytes
	binary.BigEndian.PutUint32(data[50:], 6891)    // frames
	want := 6891.0 * 1152 / 44100
	if got := Duration(data, 1000000, 0); math.Abs(got-want) > 0.001 {
		t.Fatalf("duration = %f, want %f", got, want)
	}
	if got := Duration(data, 200000, 0); got != 0 {
		t.Fatalf("truncated VBRI file: duration = %f, want 0", got)
	}
}

func TestMP4DurationInTail(t *testing.T) {
	tail := make([]byte, 4096)
	box := 1000
	// size | "mvhd" | version+flags | creation | modification | timescale | duration
	binary.BigEndian.PutUint32(tail[box:], 108)
	copy(tail[box+4:], "mvhd")
	binary.BigEndian.PutUint32(tail[box+20:], 44100)
	binary.BigEndian.PutUint32(tail[box+24:], 44100*215)
	if got := MP4Duration(tail); math.Abs(got-215) > 0.001 {
		t.Fatalf("duration = %f, want 215", got)
	}
	// "mvhd" 出现在尺寸不合法的盒子里时不能被采信。
	binary.BigEndian.PutUint32(tail[box:], 12)
	if got := MP4Duration(tail); got != 0 {
		t.Fatalf("undersized mvhd box: duration = %f, want 0", got)
	}
}

func oggPage(headerType byte, granule uint64, serial uint32, payload []byte) []byte {
	page := make([]byte, 27, 27+len(payload))
	copy(page, "OggS")
	page[5] = headerType
	binary.LittleEndian.PutUint64(page[6:], granule)
	binary.LittleEndian.PutUint32(page[14:], serial)
	return append(page, payload...)
}

func TestOggDuration(t *testing.T) {
	const serial = 0x1234
	opusHead := make([]byte, 19)
	copy(opusHead, "OpusHead")
	opusHead[8], opusHead[9] = 1, 2 // version, channels
	binary.LittleEndian.PutUint16(opusHead[10:], 312)
	opus := oggPage(2, 0, serial, opusHead)

	vorbisID := make([]byte, 30)
	copy(vorbisID, "\x01vorbis")
	binary.LittleEndian.PutUint32(vorbisID[12:], 44100)
	vorbis := oggPage(2, 0, serial, vorbisID)

	other := oggPage(4, 999999999, serial+1, nil)
	for _, tc := range []struct {
		name       string
		head, tail []byte
		want       float64
	}{
		{"opus with pre-skip", opus, oggPage(4, 48000*180+312, serial, nil), 180},
		{"vorbis", vorbis, oggPage(4, 44100*215, serial, nil), 215},
		{"ignores other stream", vorbis, append(oggPage(4, 44100*215, serial, nil), other...), 215},
		{"no end of stream page", vorbis, oggPage(0, 44100*215, serial, nil), 0},
		{"no identification header", oggPage(2, 0, serial, make([]byte, 30)), oggPage(4, 44100*215, serial, nil), 0},
	} {
		if got := OggDuration(tc.head, tc.tail); math.Abs(got-tc.want) > 0.001 {
			t.Errorf("%s: duration = %f, want %f", tc.name, got, tc.want)
		}
	}
}

func TestParsersNeverPanicOnShortInput(t *testing.T) {
	inputs := [][]byte{nil, {}, []byte("f"), []byte("fLaC"), []byte("RIFF"), []byte("RIFF\x00\x00\x00\x00WAVE"),
		[]byte("\x00\x00\x00\x08ftyp"), []byte("ID3\x03\x00\x00\x00\x00\x00\x10"), {0xff, 0xfb, 0x90}, bytes.Repeat([]byte{0xff}, 64)}
	for _, data := range inputs {
		for _, total := range []int64{0, int64(len(data)), 1 << 30} {
			_ = Duration(data, total, 0)
			_ = MP4Duration(data)
			_ = OggDuration(data, data)
		}
	}
}
