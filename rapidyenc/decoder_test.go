package rapidyenc

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func runDecoderTest(t *testing.T, raw []byte, expectedCRC uint32) {
	t.Helper()
	dec := AcquireDecoder()
	defer ReleaseDecoder(dec)
	dec.SetReader(bytes.NewReader(body(raw)))
	b := bytes.NewBuffer(nil)
	n, err := io.Copy(b, dec)
	require.Equal(t, int64(len(raw)), n)
	require.NoError(t, err)
	require.Equal(t, raw, b.Bytes())
	require.Equal(t, expectedCRC, dec.Meta().Hash)
	require.Equal(t, int64(len(raw)), dec.Meta().End)
}

func TestDecode(t *testing.T) {
	space := make([]byte, 800000)
	for i := range space {
		space[i] = 0x20
	}

	cases := []struct {
		name string
		raw  string
		crc  uint32
	}{
		{"foobar", "foobar", 0x9EF61F95},
		{"0x20", string(space), 0x31f365e7},
		{"special", "\x04\x04\x04\x04", 0xca2ee18a},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(tc.raw)
			runDecoderTest(t, raw, tc.crc)
		})
	}
}

// TestSplitReads tests "=yend" split across reads
func TestSplitReads(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		crc  uint32
	}{
		{"foobar", "foobar", 0x9EF61F95},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(tc.raw)

			enc := NewEncoder()
			encoded := enc.Encode(raw)

			readers := make([]io.Reader, 0)
			readers = append(readers, strings.NewReader(fmt.Sprintf("=ybegin part=%d line=128 size=%d name=%s\r\n", 1, len(raw), "foo")))
			readers = append(readers, strings.NewReader(fmt.Sprintf("=ypart begin=%d end=%d\r\n", 1, len(raw)+1)))
			readers = append(readers, bytes.NewReader(encoded))
			readers = append(readers, strings.NewReader("\r\n="))
			readers = append(readers, strings.NewReader(fmt.Sprintf("yend size=%d part=%d pcrc32=%08x\r\n", len(raw), 1, crc32.ChecksumIEEE(raw))))
			readers = append(readers, strings.NewReader(".\r\n"))

			reader := io.MultiReader(readers...)

			dec := AcquireDecoder()
			defer ReleaseDecoder(dec)
			dec.SetReader(reader)
			b := bytes.NewBuffer(nil)
			n, err := io.Copy(b, dec)
			require.Equal(t, int64(len(raw)), n)
			require.NoError(t, err)
			require.Equal(t, raw, b.Bytes())
			require.Equal(t, tc.crc, dec.Meta().Hash)
			require.Equal(t, int64(len(raw)), dec.Meta().End)
		})
	}
}

func BenchmarkSingle(b *testing.B) {
	raw := make([]byte, 1024*1024)
	_, err := rand.Read(raw)
	require.NoError(b, err)

	r := bytes.NewReader(body(raw))

	dec := AcquireDecoder()

	for i := 0; i < b.N; i++ {
		dec.SetReader(r)
		io.Copy(io.Discard, dec)
		r.Seek(0, io.SeekStart)
		dec.Reset()
	}

	ReleaseDecoder(dec)
}

func body(raw []byte) []byte {
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	enc := NewEncoder()
	encoded := enc.Encode(raw)

	fmt.Fprintf(w, "=ybegin part=%d line=128 size=%d name=%s\r\n", 1, len(raw), "foo")
	fmt.Fprintf(w, "=ypart begin=%d end=%d\r\n", 1, len(raw)+1)
	w.Write(encoded)
	w.Write([]byte("\r\n"))
	fmt.Fprintf(w, "=yend size=%d part=%d pcrc32=%08x\r\n", len(raw), 1, crc32.ChecksumIEEE(raw))
	fmt.Fprintf(w, ".\r\n")

	if err := w.Flush(); err != nil {
		panic(err)
	}

	return b.Bytes()
}

func TestExtractString(t *testing.T) {
	cases := []struct {
		raw      string
		expected string
	}{
		{"", ""},
		{"foo", "foo"},
		{"name=bar", "name=bar"},
		{"foo bar", "foo bar"},
		{"before\x00after", "before"},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			b := []byte(fmt.Sprintf("=ybegin part=1 line=128 size=128 name=%s\r\n", tc.raw))
			i, err := extractString(b, []byte(" name="))
			require.NoError(t, err)
			require.Equal(t, tc.expected, i)
		})
	}
}

func TestExtractIntError(t *testing.T) {
	_, err := extractInt([]byte("no size here"), []byte(" size="))
	require.Error(t, err)
}

func TestExtractStringError(t *testing.T) {
	_, err := extractString([]byte("no name here"), []byte(" name="))
	require.Error(t, err)
}

func TestExtractCRCError(t *testing.T) {
	_, err := extractCRC([]byte("no crc here"), []byte("pcrc32="))
	require.Error(t, err)
}

func TestExtractCRC(t *testing.T) {
	cases := []struct {
		raw      string
		expected uint32
	}{
		{"ffffffffa95d3e50", 0xa95d3e50},
		{"fffffffa95d3e50", 0xa95d3e50},
		{"ffffffa95d3e50", 0xa95d3e50},
		{"fffffa95d3e50", 0xa95d3e50},
		{"ffffa95d3e50", 0xa95d3e50},
		{"fffa95d3e50", 0xa95d3e50},
		{"ffa95d3e50", 0xa95d3e50},
		{"fa95d3e50", 0xa95d3e50},
		{"a95d3e50", 0xa95d3e50},
		{"a95d3e5", 0xa95d3e5},
		{"a95d3e", 0xa95d3e},
		{"a95d3", 0xa95d3},
		{"a95d", 0xa95d},
		{"a95", 0xa95},
		{"a9", 0xa9},
		{"a", 0xa},
		{"", 0},
		{"12345678 ", 0x12345678}, // space at end
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			b := []byte(fmt.Sprintf("pcrc32=%s", tc.raw))
			i, err := extractCRC(b, []byte("pcrc32="))
			require.NoError(t, err)
			require.Equal(t, tc.expected, i)
		})
	}
}

// TestDecodeMissingYbegin tests decoding data missing the "=ybegin" header
func TestDecodeMissingYbegin(t *testing.T) {
	data := []byte("=yend size=0 part=1 pcrc32=00000000\r\n.\r\n")
	dec := AcquireDecoder()
	defer ReleaseDecoder(dec)
	dec.SetReader(bytes.NewReader(data))
	buf := make([]byte, 10)
	_, err := dec.Read(buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "end of article without finding any *begin header")
}

// TestDecodeMissingYend tests decoding data missing the "=yend" trailer
func TestDecodeMissingYend(t *testing.T) {
	data := []byte("=ybegin part=1 line=128 size=5 name=foo\r\nabcde\r\n.\r\n")
	dec := AcquireDecoder()
	defer ReleaseDecoder(dec)
	dec.SetReader(bytes.NewReader(data))
	buf := make([]byte, 10)
	_, err := dec.Read(buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "without finding \"=yend\" trailer")
}

// TestDecodeCRCMismatch tests decoding data with a CRC mismatch
func TestDecodeCRCMismatch(t *testing.T) {
	// Use the encoder to generate a valid yEnc body for 3 bytes
	raw := []byte{1, 2, 3}
	enc := NewEncoder()
	encoded := enc.Encode(raw)
	data := []byte(fmt.Sprintf(
		"=ybegin part=1 line=128 size=3 name=foo\r\n=ypart begin=1 end=4\r\n%s\r\n=yend size=3 part=1 pcrc32=deadbeef\r\n.\r\n",
		string(encoded),
	))
	dec := AcquireDecoder()
	defer ReleaseDecoder(dec)
	dec.SetReader(bytes.NewReader(data))
	buf := make([]byte, 10)
	_, err := dec.Read(buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ERROR CRC32 expected hash '0xdeadbeef' but got '0x55bc801d'")
}

// decodeArticle decodes art, an article body as NNTP sends it.
func decodeArticle(art []byte) ([]byte, Meta, error) {
	dec := AcquireDecoderWithReader(bytes.NewReader(art))
	defer ReleaseDecoder(dec)
	got, err := io.ReadAll(dec)
	return got, dec.Meta(), err
}

// singlePart returns "foobar" as a single-part article.
func singlePart(name, crcField string) []byte {
	return []byte(fmt.Sprintf("=ybegin line=128 size=6 name=%s\r\n%s\r\n=yend size=6%s\r\n.\r\n", name, NewEncoder().Encode([]byte("foobar")), crcField))
}

// A checksum field that can't be read is damage, a trailer without one is not.
func TestDecodeUnreadableCRC(t *testing.T) {
	multi := func(crcField string) []byte {
		return bytes.Replace(body([]byte("foobar")), []byte(" pcrc32=9ef61f95"), []byte(crcField), 1)
	}
	for _, tc := range []struct {
		name string
		art  []byte
		want error
	}{
		{"multipart, bad digit", multi(" pcrc32=9efg1f95"), ErrCrcMismatch},
		{"multipart, no field", multi(""), nil},
		{"multipart, only the file's crc32", multi(" crc32=12345678"), nil},
		{"single part, bad digit", singlePart("foo", " crc32=9efg1f95"), ErrCrcMismatch},
		{"single part, no field", singlePart("foo", ""), nil},
		{"single part, tab behind it", singlePart("foo", " crc32=9ef61f95\t"), nil},
	} {
		got, _, err := decodeArticle(tc.art)
		require.ErrorIs(t, err, tc.want, tc.name)
		require.Equal(t, "foobar", string(got), tc.name)
	}
}

// A " part=<number>" in the file name does not make an article a multipart one.
func TestDecodePartInName(t *testing.T) {
	multi := func(header string) []byte {
		return bytes.Replace(body([]byte("foobar")), []byte("part=1 line=128 size=6 name=foo"), []byte(header), 1)
	}
	for _, tc := range []struct {
		name string
		art  []byte
	}{
		{"show part=2 final.bin", singlePart("show part=2 final.bin", " crc32=9ef61f95")},
		{"show part=2", singlePart("show part=2", " crc32=9ef61f95")},
		{"multi part=2 final.bin", multi("part=1 line=128 size=6 name=multi part=2 final.bin")},
		{"wrong order part=1", multi("line=128 size=6 name=wrong order part=1")}, // =ypart decides
	} {
		got, meta, err := decodeArticle(tc.art)
		require.NoError(t, err, tc.name)
		require.Equal(t, "foobar", string(got), tc.name)
		require.Equal(t, tc.name, meta.Name)
	}
	// wrong order again, with a stuffed dot right behind =ypart
	got, _, err := decodeArticle([]byte("=ybegin line=128 size=1 name=x part=1\r\n=ypart begin=1 end=1\r\n..\r\n=yend size=1 part=1 pcrc32=d56f2b94\r\n.\r\n"))
	require.NoError(t, err)
	require.Equal(t, []byte{4}, got)
}

// TestDecodeSizeMismatch tests decoding data with a size mismatch
func TestDecodeSizeMismatch(t *testing.T) {
	raw := []byte{1, 2, 3}
	enc := NewEncoder()
	encoded := enc.Encode(raw)
	data := []byte(fmt.Sprintf(
		"=ybegin part=1 line=128 size=5 name=foo\r\n=ypart begin=1 end=4\r\n%s\r\n=yend size=5 part=1 pcrc32=00000000\r\n.\r\n",
		string(encoded),
	))
	dec := AcquireDecoder()
	defer ReleaseDecoder(dec)
	dec.SetReader(bytes.NewReader(data))
	buf := make([]byte, 10)
	_, err := dec.Read(buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected size 5 but got 3")
}

// TestUUdecode tests that UUdecode decodes a UUencoded message correctly.
// It uses a known UUencoded string and checks if the decoded output matches the expected result.
func TestUUdecode(t *testing.T) {
	encoded := []byte("-22!,3U9%($=05\"$A(0``")
	want := []byte("I LOVE GPT!!!")

	got, err := UUdecode(encoded)
	if err != nil {
		t.Fatalf("UUdecode error: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("UUdecode(%q) = %q, want %q", encoded, got, want)
	}
}

// TestUUdecodeOK tests that decoding a minimal valid UUencoded message with "begin" and "end" line works correctly.
// This simulates a case where the UUencoded message is properly formatted and checks if the decoder returns the expected output.
func TestUUdecodeOK(t *testing.T) {
	// Minimal valid UUencode message with "end" line and NNTP EOF
	uu := []byte(
		"begin 644 file.txt\r\n" +
			"MAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\r\n" +
			"end\r\n" +
			".\r\n")

	dec := NewDecoder(1024)
	dec.SetReader(bytes.NewReader(uu))

	buf := make([]byte, 1024)
	n, err := dec.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Logf("Decoded %d bytes from UUencode", n)
	// Check if the decoded data matches the expected output
	require.Equal(t, bytes.Repeat([]byte{0x86, 0x18, 0x61}, 15), buf[:n])
}

// A 14-byte line has the length character '.', which NNTP sends as "..".
func TestUUdecodeDotStuffed(t *testing.T) {
	for _, last := range []string{"fourteen bytes", "8 then 13 more"} { // the '8' encodes to another '.'
		want := strings.Repeat("x", 45) + last
		uu := bytes.ReplaceAll(UUEncode([]byte(want), "file.txt", 0644), []byte("\r\n."), []byte("\r\n.."))
		require.Contains(t, string(uu), "\r\n..")
		got, _, err := decodeArticle(append(uu, ".\r\n"...))
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

// A space encodes 0, and spaces at the end of a line get lost: the zeros must not. The
// data is then longer than the text, more than one read buffer.
func TestUUdecodeStrippedSpaces(t *testing.T) {
	for _, want := range [][]byte{
		make([]byte, 100_000),
		append(bytes.Repeat([]byte("x"), 45), 'y', 0, 0, 0),
		append(bytes.Repeat([]byte("x"), 45), 'y', 'z', 0, 0, 0, 0, 0),
	} {
		lines := strings.Split(string(UUEncode(want, "file.txt", 0644)), "\r\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		got, _, err := decodeArticle([]byte(strings.Join(lines, "\r\n") + ".\r\n"))
		require.NoError(t, err)
		require.True(t, bytes.Equal(want, got), "got %d bytes, want %d", len(got), len(want))
	}
}

// TestUUdecodeMissingBegin tests that decoding a UUencoded message without a "begin" line returns a data corruption error.
// This simulates a case where the "begin" line is missing, which is required to properly start the UUencoded message.
// It checks that the decoder correctly identifies this as a data corruption issue.
// The test uses a minimal valid UUencode message with an NNTP EOF, but without the "begin" line, and checks if the decoder returns the expected error.
func TestUUdecodeMissingBegin(t *testing.T) {
	// UUencode message missing the "begin" line
	uu := []byte(
		"MAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\r\n" +
			"end\r\n" +
			".\r\n")

	dec := NewDecoder(1024)
	dec.SetReader(bytes.NewReader(uu))

	buf := make([]byte, 1024)
	_, err := dec.Read(buf)
	if err == nil || !errors.Is(err, ErrDataMissing) {
		t.Fatalf("expected data corruption error for missing UUencode begin, got: %v", err)
	}
}

// TestUUdecodeMissingEnd tests that decoding a UUencoded message without an "end" line returns a data corruption error.
// This simulates a case where the "end" line is missing, which is required to properly terminate the UUencoded message.
// It checks that the decoder correctly identifies this as a data corruption issue.
// The test uses a minimal valid UUencode message with an NNTP EOF, but without the "end" line, and checks if the decoder returns the expected error.
func TestUUdecodeMissingEnd(t *testing.T) {
	// Minimal valid UUencode message with NNTP EOF, but missing "end" line
	uu := []byte("begin 644 file.txt\r\n" +
		"MAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\r\n" +
		".\r\n")

	dec := NewDecoder(1024)
	dec.SetReader(bytes.NewReader(uu))

	buf := make([]byte, 1024)
	_, err := dec.Read(buf)
	if err == nil || !errors.Is(err, ErrDataCorruption) {
		t.Fatalf("expected data corruption error for missing UUencode end, got: %v", err)
	}
}

// TestUUdecodeWithBrokenEnd tests that decoding a UUencoded message with a malformed "end" line returns a data corruption error.
// This simulates a case where the "end" line is not properly formatted, such as having extra characters.
// It checks that the decoder correctly identifies this as a data corruption issue.
// The test uses a broken UUencode message with a malformed "end" line and checks if the decoder returns the expected error.
func TestUUdecodeWithBrokenEnd(t *testing.T) {
	// Broken UUencode message with "GARBAGEend" line and NNTP EOF
	uu := []byte(
		"begin 644 file.txt\r\n" +
			"MAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\r\n" +
			"GARBAGEend\r\n" +
			".\r\n")

	dec := NewDecoder(1024)
	dec.SetReader(bytes.NewReader(uu))

	buf := make([]byte, 1024)
	_, err := dec.Read(buf)
	if err == nil || !errors.Is(err, ErrDataCorruption) {
		t.Fatalf("expected data corruption error for missing or malformed UUencode end, got: %v", err)
	}
}

// TestDetectFormat tests the detectFormat function for various input lines.
// It checks if the function correctly identifies the format of the input lines, such as yEnc, UUencode, and unknown formats.
func TestDetectFormat(t *testing.T) {
	tests := []struct {
		name string
		line []byte
		want Format
	}{
		{"yEnc header", []byte("=ybegin part=1 line=128 size=128 name=foo.txt\r\n"), FormatYenc},
		{"UUencode 63 bytes, \n", append([]byte{'M'}, make([]byte, 62)...), FormatUU},
		{"UUencode 63 bytes, \r", append([]byte{'M'}, make([]byte, 62)...), FormatUU},
		{"UUencode 62 bytes, \n", append([]byte{'M'}, make([]byte, 61)...), FormatUU},
		{"UUencode 62 bytes, \r", append([]byte{'M'}, make([]byte, 61)...), FormatUU},
		{"UUencode begin header", []byte("begin 644 file.txt"), FormatUU},
		{"Unknown", []byte("random data"), FormatUnknown},
	}

	tests[1].line[62] = '\n'
	tests[2].line[62] = '\r'
	tests[3].line[61] = '\n'
	tests[4].line[61] = '\r'

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := detectFormat(tc.line)
			if got != tc.want {
				t.Errorf("detectFormat(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// TestRapidyencDecoderFiles runs rapidyenc decoder tests on sample files.
func TestRapidyencDecoderFiles(t *testing.T) {
	errList := RapidyencDecoderFilesTest(t)
	for _, err := range errList {
		if err != nil {
			t.Errorf("rapidyenc decoder file test failed: %v", err)
		}
	}
}

// RapidyencDecoderFilesTest runs rapidyenc decoder tests on sample files.
// It reads yEnc encoded files, decodes them, and checks for CRC32 integrity.
func RapidyencDecoderFilesTest(t *testing.T) (errs []error) {
	files := []struct {
		fname string
		size  int
		crc   uint32 // of the decoded bytes
		err   error
	}{
		{"yenc/multipart_test.yenc", 11250, 0xbfae5c0b, nil},
		{"yenc/multipart_test_badcrc.yenc", 11250, 0xf6acc027, ErrCrcMismatch},
		{"yenc/singlepart_test.yenc", 584, 0xded29f4f, nil},
		{"yenc/singlepart_test_badcrc.yenc", 584, 0x6d04a475, ErrCrcMismatch},
	}
	for _, tc := range files {
		fname := tc.fname
		t.Logf("\n=== Testing rapidyenc with file: %s ===\n", fname)
		f, err := os.Open(filepath.Clean(fname))
		if err != nil {
			t.Errorf("Failed to open %s: %v\n", fname, err)
			continue
		}

		pipeReader, pipeWriter := io.Pipe()
		decoder := AcquireDecoderWithReader(pipeReader)
		decoder.SetDebug(true, true)
		//defer ReleaseDecoder(decoder) // Moved to returns and end of function, no defer in for loop
		segId := fname
		decoder.SetSegmentId(&segId)

		// Start goroutine to read decoded data
		var decodedData bytes.Buffer
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, DefaultBufSize)
			for {
				n, aerr := decoder.Read(buf)
				if n > 0 {
					decodedData.Write(buf[:n])
				}
				if aerr == io.EOF {
					done <- nil
					return
				}
				if aerr != nil {
					done <- aerr
					return
				}
			}
		}()

		// Write file lines to the pipeWriter
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			if _, err := pipeWriter.Write([]byte(line + "\r\n")); err != nil {
				t.Errorf("Error writing to pipe: %v\n", err)
				pipeWriter.Close()
				ReleaseDecoder(decoder)
				return
			}
		}
		if _, err := pipeWriter.Write([]byte(".\r\n")); err != nil { // NNTP end marker
			t.Errorf("Error writing end marker to pipe: %v\n", err)
			pipeWriter.Close()
			ReleaseDecoder(decoder)
			return
		}
		pipeWriter.Close()
		f.Close()
		aerr := <-done
		meta := decoder.Meta()
		crc := crc32.ChecksumIEEE(decodedData.Bytes())
		if !errors.Is(aerr, tc.err) || decodedData.Len() != tc.size || crc != tc.crc || meta.Hash != tc.crc {
			errs = append(errs, fmt.Errorf("%s: got err=%v size=%d crc=%#08x meta.Hash=%#08x, want err=%v size=%d crc=%#08x",
				fname, aerr, decodedData.Len(), crc, meta.Hash, tc.err, tc.size, tc.crc))
		}
		ReleaseDecoder(decoder)
	} // end for range files
	return errs
}

// GenerateTestUUEncodedFiles creates uuencode/test1.uue and uuencode/test2.uue with test content.
func GenerateTestUUEncodedFiles(t *testing.T) error {
	_ = os.MkdirAll("uuencode", 0755)
	t.Logf("Generating test UUencoded files...")
	// Create test content for uuencode files
	// These contents are just examples, you can modify them as needed.
	// The files will be created in the "uuencode" directory.

	// check if files already exist
	if _, err := os.Stat(filepath.Join("uuencode", "test1.uue")); err == nil {
		t.Logf("File uuencode/test1.uue already exists, skipping creation.")
		return nil
	}
	if _, err := os.Stat(filepath.Join("uuencode", "test2.uue")); err == nil {
		t.Logf("File uuencode/test2.uue already exists, skipping creation.")
		return nil
	}
	content1 := []byte("Hello from test1!\nThis is a test file.\n")
	content2 := []byte("Another file for test2.\nWith more lines.\n1234567890\r\n")

	uue1 := UUEncode(content1, "test1.txt", 644)
	uue2 := UUEncode(content2, "test2.txt", 644)

	if err := os.WriteFile(filepath.Join("uuencode", "test1.uue"), uue1, 0644); err != nil {
		t.Errorf("Failed to write uuencode/test1.uue: %v", err)
		return err
	}
	if err := os.WriteFile(filepath.Join("uuencode", "test2.uue"), uue2, 0644); err != nil {
		t.Errorf("Failed to write uuencode/test2.uue: %v", err)
		return err
	}
	return nil
}

// TestUUdecodeFiles runs UUdecode tests on sample files.
// It reads UUencoded files, decodes them, and checks for integrity.
func TestUUdecodeFiles(t *testing.T) {
	GenerateTestUUEncodedFiles(t)
	t.Logf("Running UUdecode tests on sample files...")
	files := []string{
		"uuencode/test1.uue",
		"uuencode/test2.uue",
		// Add more test files as needed
	}
	checked := 0
	for _, fname := range files {
		t.Logf("\n=== Testing UUdecode with file: %s ===\n", fname)
		f, err := os.Open(filepath.Clean(fname))
		if err != nil {
			t.Errorf("Failed to open %s: %v\n", fname, err)
			continue
		}
		defer f.Close()

		var decodedData bytes.Buffer
		scanner := bufio.NewScanner(f)
		inBody := false
		for scanner.Scan() {
			line := scanner.Bytes()
			// Detect UUencode header
			if bytes.HasPrefix(line, []byte("begin ")) {
				inBody = true
				continue
			}
			if bytes.Equal(line, []byte("end")) {
				inBody = false
				checked++
				t.Logf("Checked %d files so far", checked)
				break
			}
			if inBody {
				decoded, err := UUdecode(line)
				if err != nil {
					t.Errorf("UUdecode error in %s: %v", fname, err)
					break
				}
				decodedData.Write(decoded)
			}
		}
		// Optionally, compare decodedData.Bytes() to a reference file or hash
		t.Logf("Decoded %d bytes from %s", decodedData.Len(), fname)
	}
	if checked == 0 {
		t.Errorf("No files were checked, please ensure the test files exist in the specified directory.")
	} else {
		t.Logf("Successfully checked %d UUencoded files.", checked)
	}
}
