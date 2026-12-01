// Package mp3 reads MPEG audio (MP3) at the level of its frames: enough to join streams of one format without decoding
// them, to put silence between them, and to know to the sample where each one starts.
package mp3

import (
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
)

// Version is the MPEG version of a frame, as its header encodes it.
type Version int

const (
	Version25 Version = 0
	Version2  Version = 2
	Version1  Version = 3
)

// ChannelMode is the channel mode of a frame, as its header encodes it.
type ChannelMode int

const (
	Stereo      ChannelMode = 0
	JointStereo ChannelMode = 1
	DualChannel ChannelMode = 2
	Mono        ChannelMode = 3
)

// HeaderLength is the length of a frame header.
const HeaderLength = 4

var (
	// bitrates are in kilobits per second, by version (1, then 2 and 2.5 alike), then layer, then the header's index.
	bitratesVersion1 = [4][15]int{
		1: {0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		2: {0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		3: {0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
	}
	bitratesVersion2 = [4][15]int{
		1: {0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		2: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		3: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	}
	sampleRates = map[Version][3]int{
		Version1:  {44100, 48000, 32000},
		Version2:  {22050, 24000, 16000},
		Version25: {11025, 12000, 8000},
	}
)

// Header is a frame header.
type Header struct {
	Version Version
	// Layer is 1, 2 or 3.
	Layer int
	// Protected says that a CRC follows the header.
	Protected bool
	// Bitrate is in bits per second.
	Bitrate int
	// SampleRate is in samples per second.
	SampleRate  int
	Padding     bool
	ChannelMode ChannelMode
}

// ParseHeader reads the frame header at the start of data. A free-format bitrate is refused: such a frame's length
// cannot be told from its header.
func ParseHeader(data []byte) (*Header, error) {
	if len(data) < HeaderLength {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %d bytes are too few for a frame header", altshiftErrors.ErrParseError, len(data)),
		)
	}

	raw := binary.BigEndian.Uint32(data)
	if raw>>21 != 0x7ff {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: no frame sync", altshiftErrors.ErrParseError), raw)
	}

	version := Version(raw >> 19 & 0b11)
	layerBits := raw >> 17 & 0b11
	bitrateIndex := raw >> 12 & 0b1111
	sampleRateIndex := raw >> 10 & 0b11

	switch {
	case version == 1:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a reserved MPEG version", altshiftErrors.ErrParseError), raw)
	case layerBits == 0:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a reserved layer", altshiftErrors.ErrParseError), raw)
	case bitrateIndex == 0:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a free-format bitrate", altshiftErrors.ErrParseError), raw)
	case bitrateIndex == 0b1111:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a bad bitrate index", altshiftErrors.ErrParseError), raw)
	case sampleRateIndex == 0b11:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a reserved sample rate", altshiftErrors.ErrParseError), raw)
	}

	layer := int(4 - layerBits)
	bitrates := bitratesVersion2
	if version == Version1 {
		bitrates = bitratesVersion1
	}

	return &Header{
		Version:     version,
		Layer:       layer,
		Protected:   raw>>16&1 == 0,
		Bitrate:     bitrates[layer][bitrateIndex] * 1000,
		SampleRate:  sampleRates[version][sampleRateIndex],
		Padding:     raw>>9&1 == 1,
		ChannelMode: ChannelMode(raw >> 6 & 0b11),
	}, nil
}

// encode makes the header's four bytes from its fields, refusing what no header encodes, so that a Header made by hand
// serves as well as a parsed one. The mode extension, copyright, original and emphasis bits are left 0.
func (header *Header) encode() (uint32, error) {
	rates, ok := sampleRates[header.Version]
	if !ok {
		return 0, altshiftErrors.NewWithTrace(fmt.Errorf("%w: MPEG version %d", altshiftErrors.ErrValidationError, header.Version))
	}
	if header.Layer < 1 || header.Layer > 3 {
		return 0, altshiftErrors.NewWithTrace(fmt.Errorf("%w: layer %d", altshiftErrors.ErrValidationError, header.Layer))
	}
	sampleRateIndex := slices.Index(rates[:], header.SampleRate)
	if sampleRateIndex < 0 {
		return 0, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: a sample rate of %d for version %d", altshiftErrors.ErrValidationError, header.SampleRate, header.Version),
		)
	}
	bitrates := bitratesVersion2[header.Layer]
	if header.Version == Version1 {
		bitrates = bitratesVersion1[header.Layer]
	}
	bitrateIndex := slices.Index(bitrates[1:], header.Bitrate/1000) + 1
	if bitrateIndex < 1 || header.Bitrate%1000 != 0 {
		return 0, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: a bitrate of %d for this version and layer", altshiftErrors.ErrValidationError, header.Bitrate),
		)
	}
	if header.ChannelMode < Stereo || header.ChannelMode > Mono {
		return 0, altshiftErrors.NewWithTrace(fmt.Errorf("%w: channel mode %d", altshiftErrors.ErrValidationError, header.ChannelMode))
	}

	//nolint:gosec // every field is checked against its range above
	raw := uint32(0x7ff)<<21 | uint32(header.Version)<<19 | uint32(4-header.Layer)<<17 |
		uint32(bitrateIndex)<<12 | uint32(sampleRateIndex)<<10 | uint32(header.ChannelMode)<<6
	if !header.Protected {
		raw |= 1 << 16
	}
	if header.Padding {
		raw |= 1 << 9
	}
	return raw, nil
}

// Samples is the number of samples per channel the frame holds.
func (header *Header) Samples() int {
	switch {
	case header.Layer == 1:
		return 384
	case header.Layer == 3 && header.Version != Version1:
		return 576
	default:
		return 1152
	}
}

// Length is the length of the frame, its header included.
func (header *Header) Length() int {
	padding := 0
	if header.Padding {
		padding = 1
	}

	switch {
	case header.Layer == 1:
		return (12*header.Bitrate/header.SampleRate + padding) * 4
	case header.Layer == 3 && header.Version != Version1:
		return 72*header.Bitrate/header.SampleRate + padding
	default:
		return 144*header.Bitrate/header.SampleRate + padding
	}
}

// sideInfoLength is the length of a Layer III frame's side information, which follows the header (and its CRC).
func (header *Header) sideInfoLength() int {
	mono := header.ChannelMode == Mono
	switch {
	case header.Version == Version1 && mono:
		return 17
	case header.Version == Version1:
		return 32
	case mono:
		return 9
	default:
		return 17
	}
}

// Frame is one frame: its header and all of its bytes, the header's included.
type Frame struct {
	Header *Header
	Data   []byte
}

// id3v2Length is the length of the ID3v2 tag at the start of data, or 0 if none is there.
func id3v2Length(data []byte) (int, error) {
	if len(data) < 10 || string(data[:3]) != "ID3" {
		return 0, nil
	}

	size := 0
	for _, b := range data[6:10] {
		if b&0x80 != 0 {
			return 0, altshiftErrors.NewWithTrace(fmt.Errorf("%w: an ID3v2 size that is not syncsafe", altshiftErrors.ErrParseError))
		}
		size = size<<7 | int(b)
	}

	length := 10 + size
	if data[5]&0x10 != 0 {
		// a footer
		length += 10
	}
	if length > len(data) {
		return 0, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: an ID3v2 tag of %d bytes in %d", altshiftErrors.ErrParseError, length, len(data)),
		)
	}

	return length, nil
}

// isInfoFrame says whether the frame is a Xing, Info or VBRI header, which describes the stream rather than holding
// audio.
func isInfoFrame(frame *Frame) bool {
	if frame.Header.Layer == 3 {
		// After the side information; LAME puts it there whether a CRC is there or not, which other encoders may count.
		offsets := []int{HeaderLength + frame.Header.sideInfoLength()}
		if frame.Header.Protected {
			offsets = append(offsets, offsets[0]+2)
		}
		for _, at := range offsets {
			if at+4 <= len(frame.Data) {
				if tag := string(frame.Data[at : at+4]); tag == "Xing" || tag == "Info" {
					return true
				}
			}
		}
	}

	at := HeaderLength + 32
	return at+4 <= len(frame.Data) && string(frame.Data[at:at+4]) == "VBRI"
}

// Frames returns the audio frames of data, in order. An ID3v2 tag before them and an ID3v1 tag after them are left
// out, and so is a first frame that is a Xing, Info or VBRI header: its counts are wrong for anything made of the
// frames. Anything else that is not a frame is an error.
func Frames(data []byte) ([]*Frame, error) {
	start, err := id3v2Length(data)
	if err != nil {
		return nil, fmt.Errorf("id3v2 length: %w", err)
	}

	end := len(data)
	var frames []*Frame
	for offset := start; offset < end; {
		// an ID3v1 tag: the last 128 bytes, where the frames end
		if end-offset == 128 && string(data[offset:offset+3]) == "TAG" {
			break
		}

		header, err := ParseHeader(data[offset:end])
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("parse header: %w", err), offset)
		}

		length := header.Length()
		if offset+length > end {
			return nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: a frame of %d bytes at %d runs past the end", altshiftErrors.ErrParseError, length, offset),
			)
		}

		frame := &Frame{Header: header, Data: data[offset : offset+length]}
		if len(frames) > 0 || !isInfoFrame(frame) {
			frames = append(frames, frame)
		}
		offset += length
	}

	return frames, nil
}

// Silence returns count frames of silence in the format of header, which must be Layer III: frames whose side
// information gives no audio data at all, which a decoder plays as silence. They carry no CRC and no padding.
func Silence(header *Header, count int) ([]byte, error) {
	if header == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("header"))
	}
	if header.Layer != 3 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: silence is made only as Layer III, not Layer %d", altshiftErrors.ErrValidationError, header.Layer),
		)
	}
	if count < 0 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %d frames of silence", altshiftErrors.ErrValidationError, count),
		)
	}

	silent := *header
	silent.Protected = false
	silent.Padding = false
	raw, err := silent.encode()
	if err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}

	frame := make([]byte, silent.Length())
	binary.BigEndian.PutUint32(frame, raw)

	data := make([]byte, 0, count*len(frame))
	for range count {
		data = append(data, frame...)
	}

	return data, nil
}

// Span is where a part lies in joined audio.
type Span struct {
	Start time.Duration
	End   time.Duration
}

// Joined is audio joined from parts.
type Joined struct {
	Data []byte
	// Parts are where each part lies, in the parts' order.
	Parts    []*Span
	Duration time.Duration
}

// samplesDuration is how long samples last at rate, in whole seconds and the rest, so that no product of the two
// overflows.
func samplesDuration(samples int64, rate int) time.Duration {
	r := int64(rate)
	return time.Duration(samples/r)*time.Second + time.Duration(samples%r)*time.Second/time.Duration(r)
}

// Join joins parts of MP3 audio, of one sample rate and channel count, into one stream, with gap's worth of silence
// between each two, rounded to whole frames, and says where each part lies in it. The parts' tags and Xing, Info and
// VBRI headers are left out. A gap needs the first frame to be Layer III.
func Join(parts [][]byte, gap time.Duration) (*Joined, error) {
	if len(parts) == 0 {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: no parts to join", altshiftErrors.ErrValidationError))
	}
	if gap < 0 {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: a gap of %s", altshiftErrors.ErrValidationError, gap))
	}

	partFrames := make([][]*Frame, len(parts))
	for i, part := range parts {
		frames, err := Frames(part)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("frames: %w", err), i+1)
		}
		if len(frames) == 0 {
			return nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: part %d holds no audio", altshiftErrors.ErrValidationError, i+1),
			)
		}
		partFrames[i] = frames
	}

	first := partFrames[0][0].Header
	mono := first.ChannelMode == Mono
	for i, frames := range partFrames {
		for _, frame := range frames {
			if frame.Header.Layer != first.Layer || frame.Header.SampleRate != first.SampleRate ||
				(frame.Header.ChannelMode == Mono) != mono {
				return nil, altshiftErrors.NewWithTrace(
					fmt.Errorf(
						"%w: part %d is not of the first part's layer, sample rate and channel count",
						altshiftErrors.ErrValidationError, i+1,
					),
				)
			}
		}
	}

	var silence []byte
	silenceSamples := 0
	if len(parts) > 1 && gap > 0 {
		frameDuration := samplesDuration(int64(first.Samples()), first.SampleRate)
		count := int(gap / frameDuration)
		if (gap%frameDuration)*2 >= frameDuration {
			count++
		}
		var err error
		if silence, err = Silence(first, count); err != nil {
			return nil, fmt.Errorf("silence: %w", err)
		}
		silenceSamples = count * first.Samples()
	}

	joined := &Joined{Parts: make([]*Span, len(parts))}
	var samples int64
	for i, frames := range partFrames {
		if i > 0 {
			joined.Data = append(joined.Data, silence...)
			samples += int64(silenceSamples)
		}

		start := samples
		for _, frame := range frames {
			joined.Data = append(joined.Data, frame.Data...)
			samples += int64(frame.Header.Samples())
		}
		joined.Parts[i] = &Span{
			Start: samplesDuration(start, first.SampleRate),
			End:   samplesDuration(samples, first.SampleRate),
		}
	}
	joined.Duration = samplesDuration(samples, first.SampleRate)

	return joined, nil
}
