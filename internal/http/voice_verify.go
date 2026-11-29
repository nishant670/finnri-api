package http

import "encoding/binary"

/*
How long a voice clip really is (SEC-15).

The `mvhd` box states a length, but it is only a label: changing it leaves the
audio as it was. What a decoder plays is the list of AAC packets in the sample
table, and an AAC packet is always 1,024 samples at the rate in the codec's own
settings. So packets × 1,024 ÷ rate is the playing time. It matched real files
from two encoders to within 0.16 s.

That holds only while the table lists all the audio, so a file also has to look
like what a phone records: one sound track of AAC-LC, in one piece, with nearly
every byte accounted for by the table. Every recorder Finnri has used writes
that (the app and its Google Play build, and the home-screen widget), all
through Android's own recorder and MPEG-4 writer.
*/

const (
	// voiceMaxUnlistedBytes is what a file may hold beside its listed audio:
	// headers, the tables, and padding some writers reserve for them. The test
	// recordings, 88 s long, needed 16 KB.
	voiceMaxUnlistedBytes = 256 * 1024
	// aacSamplesPerPacket is fixed for AAC-LC. (A 960-sample variant exists; it
	// would only make this reading longer than the truth, by 7%.)
	aacSamplesPerPacket = 1024
	aacLowComplexity    = 2
)

var aacSampleRates = []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

type mp4Box struct {
	kind string
	body []byte
}

// mp4Boxes splits data into the boxes directly inside it. False if any box is
// malformed or runs past the end.
func mp4Boxes(data []byte) ([]mp4Box, bool) {
	var boxes []mp4Box
	for offset := 0; offset+8 <= len(data); {
		size := uint64(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := string(data[offset+4 : offset+8])
		header := uint64(8)
		switch size {
		case 0:
			size = uint64(len(data) - offset)
		case 1:
			if offset+16 > len(data) {
				return nil, false
			}
			size = binary.BigEndian.Uint64(data[offset+8 : offset+16])
			header = 16
		}
		// Compared against what is left, so a huge size cannot wrap around.
		if size < header || size > uint64(len(data)-offset) {
			return nil, false
		}
		boxes = append(boxes, mp4Box{kind, data[offset+int(header) : offset+int(size)]})
		offset += int(size)
	}
	return boxes, true
}

func boxesOfKind(boxes []mp4Box, kind string) [][]byte {
	var found [][]byte
	for _, box := range boxes {
		if box.kind == kind {
			found = append(found, box.body)
		}
	}
	return found
}

// mp4AudioSeconds is how long the audio listed in an MPEG-4 file plays for, and
// why that can't be trusted to be all of it ("" when it can). The length is
// also given for a file with unlisted bytes, as the least it can be.
func mp4AudioSeconds(data []byte) (float64, string) {
	top, ok := mp4Boxes(data)
	if !ok || len(boxesOfKind(top, "moov")) != 1 {
		return 0, "not_mp4"
	}
	moov, ok := mp4Boxes(boxesOfKind(top, "moov")[0])
	if !ok {
		return 0, "not_mp4"
	}
	// Fragments carry audio the sample table never mentions.
	if len(boxesOfKind(top, "moof")) > 0 || len(boxesOfKind(moov, "mvex")) > 0 {
		return 0, "fragmented"
	}
	tracks := boxesOfKind(moov, "trak")
	if len(tracks) != 1 {
		return 0, "tracks"
	}
	media, ok := mp4Child(tracks[0], "mdia")
	if !ok {
		return 0, "no_samples"
	}
	handler, ok := mp4Child(media, "hdlr")
	if !ok || len(handler) < 12 || string(handler[8:12]) != "soun" {
		return 0, "not_audio"
	}
	table := media
	for _, kind := range []string{"minf", "stbl"} {
		if table, ok = mp4Child(table, kind); !ok {
			return 0, "no_samples"
		}
	}
	description, ok := mp4Child(table, "stsd")
	if !ok {
		return 0, "no_samples"
	}
	rate, ok := aacRate(description)
	if !ok {
		return 0, "codec"
	}
	sizes, ok := mp4Child(table, "stsz")
	if !ok {
		return 0, "no_samples"
	}
	packets, listed, ok := sampleSizes(sizes, uint64(len(data)))
	if !ok {
		return 0, "no_samples"
	}
	seconds := float64(packets) * aacSamplesPerPacket / float64(rate)
	if uint64(len(data))-listed > voiceMaxUnlistedBytes {
		return seconds, "unlisted_bytes"
	}
	return seconds, ""
}

func mp4Child(data []byte, kind string) ([]byte, bool) {
	boxes, ok := mp4Boxes(data)
	found := boxesOfKind(boxes, kind)
	if !ok || len(found) != 1 {
		return nil, false
	}
	return found[0], true
}

// sampleSizes reads an `stsz` box: how many packets, and their bytes in all.
// False for an empty table, or one listing more than the file holds.
func sampleSizes(body []byte, fileBytes uint64) (packets, total uint64, ok bool) {
	if len(body) < 12 {
		return 0, 0, false
	}
	uniform := uint64(binary.BigEndian.Uint32(body[4:8]))
	packets = uint64(binary.BigEndian.Uint32(body[8:12]))
	if uniform > 0 {
		total = uniform * packets
	} else {
		if packets > uint64(len(body)-12)/4 {
			return 0, 0, false
		}
		for index := range int(packets) {
			total += uint64(binary.BigEndian.Uint32(body[12+4*index:]))
		}
	}
	return packets, total, packets > 0 && total > 0 && total <= fileBytes
}

// aacRate reads the sample rate from an `stsd` box holding one AAC-LC entry.
func aacRate(stsd []byte) (int, bool) {
	if len(stsd) < 8 || binary.BigEndian.Uint32(stsd[4:8]) != 1 {
		return 0, false
	}
	entries, ok := mp4Boxes(stsd[8:])
	if !ok || len(entries) != 1 || entries[0].kind != "mp4a" || len(entries[0].body) < 28 {
		return 0, false
	}
	// The sound entry's fixed fields, longer in QuickTime's version 1.
	fixed := 28
	if binary.BigEndian.Uint16(entries[0].body[8:10]) == 1 {
		fixed += 16
	}
	if len(entries[0].body) < fixed {
		return 0, false
	}
	esds, ok := mp4Child(entries[0].body[fixed:], "esds")
	if !ok || len(esds) < 4 {
		return 0, false
	}
	stream, ok := mp4Descriptor(esds[4:], 0x03)
	if !ok || len(stream) < 3 {
		return 0, false
	}
	// After the stream id come flags naming optional fields to step over.
	flags, rest := stream[2], stream[3:]
	if flags&0x80 != 0 {
		if len(rest) < 2 {
			return 0, false
		}
		rest = rest[2:]
	}
	if flags&0x40 != 0 {
		if len(rest) < 1 || len(rest) < 1+int(rest[0]) {
			return 0, false
		}
		rest = rest[1+int(rest[0]):]
	}
	if flags&0x20 != 0 {
		if len(rest) < 2 {
			return 0, false
		}
		rest = rest[2:]
	}
	decoder, ok := mp4Descriptor(rest, 0x04)
	// 0x40 is MPEG-4 audio; 0x67 is its MPEG-2 AAC-LC form.
	if !ok || len(decoder) < 13 || (decoder[0] != 0x40 && decoder[0] != 0x67) {
		return 0, false
	}
	config, ok := mp4Descriptor(decoder[13:], 0x05)
	if !ok {
		return 0, false
	}
	return aacConfigRate(config)
}

// mp4Descriptor returns the body of the first MPEG-4 descriptor, which must
// carry this tag. Its length is up to four bytes of seven bits each.
func mp4Descriptor(data []byte, tag byte) ([]byte, bool) {
	if len(data) < 2 || data[0] != tag {
		return nil, false
	}
	length := 0
	for index := 1; index <= 4 && index < len(data); index++ {
		length = length<<7 | int(data[index]&0x7f)
		if data[index]&0x80 == 0 {
			body := data[index+1:]
			if length > len(body) {
				return nil, false
			}
			return body[:length], true
		}
	}
	return nil, false
}

// aacConfigRate reads an AudioSpecificConfig: five bits of object type, four of
// rate index, or 15 followed by the rate itself.
func aacConfigRate(config []byte) (int, bool) {
	if len(config) < 2 || config[0]>>3 != aacLowComplexity {
		return 0, false
	}
	index := int(config[0]&0x07)<<1 | int(config[1]>>7)
	if index < len(aacSampleRates) {
		return aacSampleRates[index], true
	}
	if index != 15 || len(config) < 5 {
		return 0, false
	}
	bits := uint64(config[1])<<32 | uint64(config[2])<<24 | uint64(config[3])<<16 | uint64(config[4])<<8
	rate := int(bits >> 15 & 0xFFFFFF)
	return rate, rate >= 7350 && rate <= 96000
}
