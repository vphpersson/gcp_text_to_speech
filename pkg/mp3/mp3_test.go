package mp3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
)

const (
	// googleHeader is the header of every frame of Google's Text-to-Speech MP3: MPEG-2 Layer III, 32 kbit/s, 24 kHz,
	// mono, no CRC; 96 bytes and 576 samples (24 ms) a frame.
	googleHeader uint32 = 0xfff344c4
	// mpeg1Header is MPEG-1 Layer III, 128 kbit/s, 44.1 kHz, joint stereo, no CRC.
	mpeg1Header uint32 = 0xfffb9064
	// layer2Header is MPEG-1 Layer II, 192 kbit/s, 48 kHz, stereo, no CRC.
	layer2Header uint32 = 0xfffda404
	// layer2Header44 is MPEG-1 Layer II, 160 kbit/s, 44.1 kHz, stereo, no CRC: mpeg1Header's rate, another layer.
	layer2Header44 uint32 = 0xfffd9004
	// frameDuration is how long one of Google's frames lasts.
	frameDuration = 24 * time.Millisecond
)

// frame makes a frame of the header, its payload filled with fill.
func frame(t *testing.T, raw uint32, fill byte) []byte {
	t.Helper()

	header, err := ParseHeader(binary.BigEndian.AppendUint32(nil, raw))
	if err != nil {
		t.Fatalf("parse header: %v", err)
	}
	data := bytes.Repeat([]byte{fill}, header.Length())
	binary.BigEndian.PutUint32(data, raw)
	return data
}

// stream makes count frames of the header, each filled with its own index, so that frames can be told apart.
func stream(t *testing.T, raw uint32, count int) []byte {
	t.Helper()

	data := make([]byte, 0, count)
	for i := range count {
		data = append(data, frame(t, raw, byte(i+1))...)
	}
	return data
}

// infoFrame makes a frame of Google's format holding a Xing or Info tag where an encoder puts one.
func infoFrame(t *testing.T, tag string) []byte {
	t.Helper()

	data := frame(t, googleHeader, 0)
	copy(data[HeaderLength+9:], tag)
	return data
}

// protectedInfoFrame makes a frame of Google's format but with a CRC, holding an Info tag shift bytes after the side
// information.
func protectedInfoFrame(t *testing.T, shift int) []byte {
	t.Helper()

	data := frame(t, googleHeader&^(1<<16), 0)
	copy(data[HeaderLength+9+shift:], "Info")
	return data
}

// id3v2 makes an ID3v2 tag with a body of size bytes.
func id3v2(size int) []byte {
	return append([]byte{'I', 'D', '3', 4, 0, 0, byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}, make([]byte, size)...)
}

func TestParseHeader(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		data     []byte
		expected *Header
		length   int
		samples  int
		wantErr  error
	}{
		{
			name:     "Google's",
			data:     binary.BigEndian.AppendUint32(nil, googleHeader),
			expected: &Header{Version: Version2, Layer: 3, Bitrate: 32000, SampleRate: 24000, ChannelMode: Mono},
			length:   96,
			samples:  576,
		},
		{
			name:     "MPEG-1 Layer III",
			data:     binary.BigEndian.AppendUint32(nil, mpeg1Header),
			expected: &Header{Version: Version1, Layer: 3, Bitrate: 128000, SampleRate: 44100, ChannelMode: JointStereo},
			length:   417,
			samples:  1152,
		},
		{
			name:     "MPEG-1 Layer III, padded",
			data:     binary.BigEndian.AppendUint32(nil, mpeg1Header|1<<9),
			expected: &Header{Version: Version1, Layer: 3, Bitrate: 128000, SampleRate: 44100, Padding: true, ChannelMode: JointStereo},
			length:   418,
			samples:  1152,
		},
		{
			name:     "MPEG-1 Layer III with a CRC",
			data:     binary.BigEndian.AppendUint32(nil, mpeg1Header&^(1<<16)),
			expected: &Header{Version: Version1, Layer: 3, Protected: true, Bitrate: 128000, SampleRate: 44100, ChannelMode: JointStereo},
			length:   417,
			samples:  1152,
		},
		{
			name:     "MPEG-1 Layer II",
			data:     binary.BigEndian.AppendUint32(nil, layer2Header),
			expected: &Header{Version: Version1, Layer: 2, Bitrate: 192000, SampleRate: 48000, ChannelMode: Stereo},
			length:   576,
			samples:  1152,
		},
		{
			name:     "MPEG-2.5 Layer III",
			data:     []byte{0xff, 0xe3, 0x10, 0xc4},
			expected: &Header{Version: Version25, Layer: 3, Bitrate: 8000, SampleRate: 11025, ChannelMode: Mono},
			length:   52,
			samples:  576,
		},
		{name: "too short", data: []byte{0xff, 0xf3, 0x44}, wantErr: altshiftErrors.ErrParseError},
		{name: "no sync", data: []byte{0x49, 0x44, 0x33, 0x04}, wantErr: altshiftErrors.ErrParseError},
		{name: "a reserved version", data: []byte{0xff, 0xeb, 0x44, 0xc4}, wantErr: altshiftErrors.ErrParseError},
		{name: "a reserved layer", data: []byte{0xff, 0xf1, 0x44, 0xc4}, wantErr: altshiftErrors.ErrParseError},
		{name: "a free-format bitrate", data: []byte{0xff, 0xf3, 0x04, 0xc4}, wantErr: altshiftErrors.ErrParseError},
		{name: "a bad bitrate", data: []byte{0xff, 0xf3, 0xf4, 0xc4}, wantErr: altshiftErrors.ErrParseError},
		{name: "a reserved sample rate", data: []byte{0xff, 0xf3, 0x4c, 0xc4}, wantErr: altshiftErrors.ErrParseError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			header, err := ParseHeader(testCase.data)
			if testCase.wantErr != nil {
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("err = %v, want %v", err, testCase.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if *header != *testCase.expected {
				t.Errorf("header = %+v, want %+v", *header, *testCase.expected)
			}
			// Encoded again, the header is what was read, but for the bits after the channel mode, which are left 0.
			raw, err := header.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if want := binary.BigEndian.Uint32(testCase.data) &^ 0x3f; raw != want {
				t.Errorf("encoded %#08x, want %#08x", raw, want)
			}
			if length := header.Length(); length != testCase.length {
				t.Errorf("length = %d, want %d", length, testCase.length)
			}
			if samples := header.Samples(); samples != testCase.samples {
				t.Errorf("samples = %d, want %d", samples, testCase.samples)
			}
		})
	}
}

func TestFrames(t *testing.T) {
	t.Parallel()

	three := stream(t, googleHeader, 3)
	tagV1 := append([]byte("TAG"), make([]byte, 125)...)

	testCases := []struct {
		name string
		data []byte
		// expected is the frames' bytes, joined.
		expected []byte
		count    int
		wantErr  error
	}{
		{name: "frames", data: three, expected: three, count: 3},
		{name: "no data", data: nil, expected: nil, count: 0},
		{name: "an ID3v2 tag first", data: append(id3v2(300), three...), expected: three, count: 3},
		{name: "an ID3v1 tag last", data: append(bytes.Clone(three), tagV1...), expected: three, count: 3},
		{name: "a Xing header first", data: append(infoFrame(t, "Xing"), three...), expected: three, count: 3},
		{name: "an Info header first", data: append(infoFrame(t, "Info"), three...), expected: three, count: 3},
		{name: "a protected Info header, where LAME puts it", data: append(protectedInfoFrame(t, 0), three...), expected: three, count: 3},
		{name: "a protected Info header, after the CRC", data: append(protectedInfoFrame(t, 2), three...), expected: three, count: 3},
		{
			name:     "an Info header later, which is not a header",
			data:     append(bytes.Clone(three), infoFrame(t, "Info")...),
			expected: append(bytes.Clone(three), infoFrame(t, "Info")...),
			count:    4,
		},
		{name: "frames of other formats", data: append(stream(t, mpeg1Header, 2), stream(t, layer2Header, 1)...), count: 3},
		{name: "garbage after the frames", data: append(bytes.Clone(three), "garbage"...), wantErr: altshiftErrors.ErrParseError},
		{name: "a frame cut short", data: three[:len(three)-1], wantErr: altshiftErrors.ErrParseError},
		{name: "an ID3v2 tag longer than the data", data: id3v2(300)[:100], wantErr: altshiftErrors.ErrParseError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			frames, err := Frames(testCase.data)
			if testCase.wantErr != nil {
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("err = %v, want %v", err, testCase.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(frames) != testCase.count {
				t.Fatalf("%d frames, want %d", len(frames), testCase.count)
			}
			if testCase.expected == nil {
				return
			}
			var joined []byte
			for _, f := range frames {
				joined = append(joined, f.Data...)
			}
			if !bytes.Equal(joined, testCase.expected) {
				t.Errorf("the frames are not the expected bytes")
			}
		})
	}
}

func TestSilence(t *testing.T) {
	t.Parallel()

	parse := func(raw uint32) *Header {
		header, err := ParseHeader(binary.BigEndian.AppendUint32(nil, raw))
		if err != nil {
			t.Fatalf("parse header: %v", err)
		}
		return header
	}

	testCases := []struct {
		name    string
		header  *Header
		count   int
		wantErr bool
	}{
		{name: "Google's format", header: parse(googleHeader), count: 3},
		{name: "a padded frame with a CRC, as a template", header: parse(mpeg1Header&^(1<<16) | 1<<9), count: 2},
		{name: "none", header: parse(googleHeader), count: 0},
		{
			name:   "a header made by hand",
			header: &Header{Version: Version2, Layer: 3, Bitrate: 32000, SampleRate: 24000, ChannelMode: Mono},
			count:  2,
		},
		{name: "a header made by hand, without a sample rate", header: &Header{Version: Version2, Layer: 3, Bitrate: 32000}, count: 1, wantErr: true},
		{name: "a header made by hand, without a bitrate", header: &Header{Version: Version2, Layer: 3, SampleRate: 24000}, count: 1, wantErr: true},
		{
			name:    "a header made by hand, with a bitrate no header encodes",
			header:  &Header{Version: Version2, Layer: 3, Bitrate: 33000, SampleRate: 24000, ChannelMode: Mono},
			count:   1,
			wantErr: true,
		},
		{name: "Layer II", header: parse(layer2Header), count: 1, wantErr: true},
		{name: "a negative count", header: parse(googleHeader), count: -1, wantErr: true},
		{name: "no header", header: nil, count: 1, wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			data, err := Silence(testCase.header, testCase.count)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if testCase.wantErr {
				return
			}

			frames, err := Frames(data)
			if err != nil {
				t.Fatalf("frames: %v", err)
			}
			if len(frames) != testCase.count {
				t.Fatalf("%d frames, want %d", len(frames), testCase.count)
			}
			for _, f := range frames {
				h := f.Header
				if h.Protected || h.Padding {
					t.Errorf("a silent frame is protected (%v) or padded (%v)", h.Protected, h.Padding)
				}
				if h.Version != testCase.header.Version || h.Layer != 3 || h.Bitrate != testCase.header.Bitrate ||
					h.SampleRate != testCase.header.SampleRate || h.ChannelMode != testCase.header.ChannelMode {
					t.Errorf("a silent frame's header is %+v, unlike the template %+v", h, testCase.header)
				}
				// No main data begins before it and no granule has bits: the side information and all after it are 0.
				if !bytes.Equal(f.Data[HeaderLength:], make([]byte, len(f.Data)-HeaderLength)) {
					t.Errorf("a silent frame holds data")
				}
			}
		})
	}
}

func TestJoin(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		parts [][]byte
		gap   time.Duration
		// expected are the parts' spans; silence is how many frames of it are between two parts.
		expected []*Span
		silence  int
		wantErr  bool
	}{
		{
			name:     "one part",
			parts:    [][]byte{stream(t, googleHeader, 5)},
			gap:      time.Second,
			expected: []*Span{{Start: 0, End: 5 * frameDuration}},
		},
		{
			name:     "two parts with a second between them",
			parts:    [][]byte{stream(t, googleHeader, 5), stream(t, googleHeader, 3)},
			gap:      time.Second,
			silence:  42, // 1 s / 24 ms = 41.7
			expected: []*Span{{Start: 0, End: 5 * frameDuration}, {Start: 47 * frameDuration, End: 50 * frameDuration}},
		},
		{
			name:     "three parts without a gap",
			parts:    [][]byte{stream(t, googleHeader, 2), stream(t, googleHeader, 2), stream(t, googleHeader, 1)},
			expected: []*Span{{0, 2 * frameDuration}, {2 * frameDuration, 4 * frameDuration}, {4 * frameDuration, 5 * frameDuration}},
		},
		{
			name:     "a part with tags and an Info header",
			parts:    [][]byte{append(append(id3v2(20), infoFrame(t, "Info")...), stream(t, googleHeader, 2)...), stream(t, googleHeader, 1)},
			gap:      48 * time.Millisecond,
			silence:  2,
			expected: []*Span{{0, 2 * frameDuration}, {4 * frameDuration, 5 * frameDuration}},
		},
		{
			name:     "a gap shorter than half a frame",
			parts:    [][]byte{stream(t, googleHeader, 1), stream(t, googleHeader, 1)},
			gap:      11 * time.Millisecond,
			expected: []*Span{{0, frameDuration}, {frameDuration, 2 * frameDuration}},
		},
		{
			name:     "a gap of exactly half a frame",
			parts:    [][]byte{stream(t, googleHeader, 1), stream(t, googleHeader, 1)},
			gap:      12 * time.Millisecond,
			silence:  1,
			expected: []*Span{{0, frameDuration}, {2 * frameDuration, 3 * frameDuration}},
		},
		{
			name:    "parts of two layers",
			parts:   [][]byte{stream(t, mpeg1Header, 1), stream(t, layer2Header44, 1)},
			wantErr: true,
		},
		{name: "no parts", parts: nil, wantErr: true},
		{name: "an empty part", parts: [][]byte{stream(t, googleHeader, 1), nil}, wantErr: true},
		{name: "a part that is not MP3", parts: [][]byte{stream(t, googleHeader, 1), []byte("audio")}, wantErr: true},
		{name: "a negative gap", parts: [][]byte{stream(t, googleHeader, 1)}, gap: -time.Second, wantErr: true},
		{
			name:    "parts of two sample rates",
			parts:   [][]byte{stream(t, googleHeader, 1), stream(t, mpeg1Header, 1)},
			wantErr: true,
		},
		{
			name:    "a gap after Layer II",
			parts:   [][]byte{stream(t, layer2Header, 1), stream(t, layer2Header, 1)},
			gap:     time.Second,
			wantErr: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			joined, err := Join(testCase.parts, testCase.gap)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if testCase.wantErr {
				return
			}

			if len(joined.Parts) != len(testCase.expected) {
				t.Fatalf("%d spans, want %d", len(joined.Parts), len(testCase.expected))
			}
			for i, span := range joined.Parts {
				if *span != *testCase.expected[i] {
					t.Errorf("part %d spans %+v, want %+v", i+1, *span, *testCase.expected[i])
				}
			}
			if want := testCase.expected[len(testCase.expected)-1].End; joined.Duration != want {
				t.Errorf("duration = %s, want %s", joined.Duration, want)
			}

			// The joined audio is the parts' audio frames, in order, with the silence between them.
			frames, err := Frames(joined.Data)
			if err != nil {
				t.Fatalf("frames of the joined audio: %v", err)
			}
			var expected []byte
			for i, part := range testCase.parts {
				if i > 0 {
					silence, err := Silence(frames[0].Header, testCase.silence)
					if err != nil {
						t.Fatalf("silence: %v", err)
					}
					expected = append(expected, silence...)
				}
				partFrames, err := Frames(part)
				if err != nil {
					t.Fatalf("frames of a part: %v", err)
				}
				for _, f := range partFrames {
					expected = append(expected, f.Data...)
				}
			}
			if !bytes.Equal(joined.Data, expected) {
				t.Errorf("the joined audio is not the parts with %d frames of silence between them", testCase.silence)
			}
		})
	}
}

func TestSamplesDuration(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		samples  int64
		rate     int
		expected time.Duration
	}{
		{name: "a frame of Google's", samples: 576, rate: 24000, expected: 24 * time.Millisecond},
		{name: "a frame at 44.1 kHz", samples: 1152, rate: 44100, expected: 26122448 * time.Nanosecond},
		{name: "107 hours at 24 kHz, past where samples times a second overflows", samples: 107 * 3600 * 24000, rate: 24000, expected: 107 * time.Hour},
		{name: "a thousand hours at 48 kHz", samples: 1000 * 3600 * 48000, rate: 48000, expected: 1000 * time.Hour},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := samplesDuration(testCase.samples, testCase.rate); got != testCase.expected {
				t.Errorf("duration = %s, want %s", got, testCase.expected)
			}
		})
	}
}
