// Package audioprobe reads the real duration of an audio stream from a few
// kilobytes of its container, without decoding. It is used to tell a complete
// track from a 30–60 second preview that a platform serves under the full
// track's metadata.
//
// All functions are pure and safe for concurrent use.
package audioprobe

import (
	"bytes"
	"encoding/binary"
)

// Duration returns the playback length in seconds that the container header
// in data declares, or 0 when it cannot be determined. total is the full file
// size (0 if unknown) and offset is where data starts inside the file; both are
// used to reject truncated files and to estimate constant-bitrate MP3.
//
// Supported: FLAC STREAMINFO, RIFF/WAVE, MP4/M4A mvhd (when it is in data),
// and MP3 (Xing/Info, VBRI or at least eight identical CBR frames).
func Duration(data []byte, total, offset int64) float64 {
	if bytes.HasPrefix(data, []byte("fLaC")) && len(data) >= 42 && data[4]&0x7f == 0 && binary.BigEndian.Uint32(data[4:8])&0xffffff == 34 {
		packed := binary.BigEndian.Uint64(data[18:26])
		if rate := packed >> 44; rate > 0 {
			return float64(packed&0xfffffffff) / float64(rate)
		}
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		if total > 0 && int64(binary.LittleEndian.Uint32(data[4:8]))+8 > total {
			return 0
		}
		var rate uint32
		for pos := 12; pos+8 <= len(data); {
			size := int64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
			if string(data[pos:pos+4]) == "fmt " && pos+20 <= len(data) && size >= 16 {
				rate = binary.LittleEndian.Uint32(data[pos+16 : pos+20])
			}
			if string(data[pos:pos+4]) == "data" && rate > 0 {
				return float64(size) / float64(rate)
			}
			if size > int64(len(data)-pos-8) {
				break
			}
			pos += 8 + int(size) + int(size%2)
		}
	}
	if len(data) >= 8 && string(data[4:8]) == "ftyp" {
		return MP4Duration(data)
	}
	return MP3Duration(data, total, offset)
}

// ID3Size returns the byte length of a leading ID3v2 tag, including the
// footer when present, or 0 if data does not start with one.
func ID3Size(data []byte) int64 {
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return 0
	}
	var size int64
	for _, value := range data[6:10] {
		if value&0x80 != 0 {
			return 0
		}
		size = size<<7 | int64(value)
	}
	size += 10
	if data[3] == 4 && data[5]&0x10 != 0 {
		size += 10
	}
	return size
}

type mp3Frame struct {
	rate, samples, bitrate, size, side, crc int
}

func readMP3Frame(data []byte) (mp3Frame, bool) {
	if len(data) < 4 || data[0] != 0xff || data[1]&0xe0 != 0xe0 || data[1]&6 != 2 {
		return mp3Frame{}, false
	}
	version, index, sampleIndex := data[1]>>3&3, data[2]>>4, data[2]>>2&3
	if version == 1 || index == 0 || index == 15 || sampleIndex == 3 {
		return mp3Frame{}, false
	}
	f := mp3Frame{rate: []int{44100, 48000, 32000}[sampleIndex], samples: 1152, side: 32}
	if data[1]&1 == 0 {
		f.crc = 2
	}
	mono := data[3]>>6 == 3
	if version == 3 {
		f.bitrate = []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}[index]
		if mono {
			f.side = 17
		}
	} else {
		f.rate /= 2
		if version == 0 {
			f.rate /= 2
		}
		f.samples, f.side = 576, 17
		f.bitrate = []int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}[index]
		if mono {
			f.side = 9
		}
	}
	f.size = f.samples*f.bitrate*1000/(8*f.rate) + int(data[2]>>1&1)
	return f, true
}

// MP3Duration finds the first pair of consecutive MPEG audio frames in data and
// derives the duration from a Xing/Info or VBRI header, falling back to the
// remaining file size when at least eight frames share the same bitrate.
func MP3Duration(data []byte, total, offset int64) float64 {
	start := int(ID3Size(data))
	for pos := start; pos+4 <= len(data); pos++ {
		frame, ok := readMP3Frame(data[pos:])
		if !ok || pos+frame.size+4 > len(data) {
			continue
		}
		next, ok := readMP3Frame(data[pos+frame.size:])
		if !ok || next.rate != frame.rate || next.samples != frame.samples {
			continue
		}
		available := total - offset - int64(pos)
		xing := pos + 4 + frame.crc + frame.side
		if xing+12 <= len(data) && (string(data[xing:xing+4]) == "Xing" || string(data[xing:xing+4]) == "Info") {
			flags := binary.BigEndian.Uint32(data[xing+4 : xing+8])
			if flags&1 != 0 {
				frames := binary.BigEndian.Uint32(data[xing+8 : xing+12])
				if flags&2 != 0 && xing+16 <= len(data) && total > 0 && int64(binary.BigEndian.Uint32(data[xing+12:xing+16])) > available+1024 {
					return 0
				}
				return float64(frames) * float64(frame.samples) / float64(frame.rate)
			}
		}
		vbri := pos + 36
		if vbri+18 <= len(data) && string(data[vbri:vbri+4]) == "VBRI" {
			if total > 0 && int64(binary.BigEndian.Uint32(data[vbri+10:vbri+14])) > available+1024 {
				return 0
			}
			return float64(binary.BigEndian.Uint32(data[vbri+14:vbri+18])) * float64(frame.samples) / float64(frame.rate)
		}
		// 无 VBR 头时，至少检查连续八帧确为相同码率，再用实际文件长度估算。
		count, current := 0, pos
		for current+4 <= len(data) && count < 24 {
			part, valid := readMP3Frame(data[current:])
			if !valid || part.bitrate != frame.bitrate || part.rate != frame.rate || current+part.size > len(data) {
				break
			}
			count++
			current += part.size
		}
		if count >= 8 && available > 0 {
			return float64(available) * 8 / float64(frame.bitrate*1000)
		}
		return 0
	}
	return 0
}

// MP4Duration scans data for an mvhd box and returns duration / timescale.
// Callers pass the file tail when the moov box is stored at the end.
func MP4Duration(data []byte) float64 {
	for start := 0; start+28 <= len(data); {
		index := bytes.Index(data[start:], []byte("mvhd"))
		if index < 0 {
			break
		}
		index += start
		start = index + 4
		if index < 4 || index+24 > len(data) {
			continue
		}
		size := binary.BigEndian.Uint32(data[index-4 : index])
		version := data[index+4]
		if size < 108 || version > 1 || !bytes.Equal(data[index+5:index+8], []byte{0, 0, 0}) {
			continue
		}
		var scale uint32
		var duration uint64
		if version == 0 {
			scale = binary.BigEndian.Uint32(data[index+16 : index+20])
			duration = uint64(binary.BigEndian.Uint32(data[index+20 : index+24]))
		} else if size >= 120 && index+36 <= len(data) {
			scale = binary.BigEndian.Uint32(data[index+24 : index+28])
			duration = binary.BigEndian.Uint64(data[index+28 : index+36])
		}
		if scale > 0 && duration > 0 {
			return float64(duration) / float64(scale)
		}
	}
	return 0
}

// OggDuration reads the sample rate from the Opus or Vorbis identification
// header in head and the final granule position of the same logical stream in
// tail.
func OggDuration(head, tail []byte) float64 {
	if len(head) < 27 {
		return 0
	}
	var rate, skip uint32
	if pos := bytes.Index(head, []byte("OpusHead")); pos >= 0 && pos+12 <= len(head) {
		rate, skip = 48000, uint32(binary.LittleEndian.Uint16(head[pos+10:pos+12]))
	} else if pos := bytes.Index(head, []byte("\x01vorbis")); pos >= 0 && pos+16 <= len(head) {
		rate = binary.LittleEndian.Uint32(head[pos+12 : pos+16])
	}
	if rate == 0 {
		return 0
	}
	serial := binary.LittleEndian.Uint32(head[14:18])
	for pos := len(tail) - 27; pos >= 0; pos-- {
		if string(tail[pos:pos+4]) != "OggS" || tail[pos+4] != 0 || tail[pos+5]&4 == 0 || binary.LittleEndian.Uint32(tail[pos+14:pos+18]) != serial {
			continue
		}
		granule := binary.LittleEndian.Uint64(tail[pos+6 : pos+14])
		if granule > uint64(skip) && granule < 1<<63 {
			return float64(granule-uint64(skip)) / float64(rate)
		}
	}
	return 0
}
