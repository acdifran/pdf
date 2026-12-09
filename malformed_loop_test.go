package pdf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

type xrefEntry struct {
	body string
	strm int
	idx  int
}

// A cross-reference stream, because a classic xref table can't mark an object
// as compressed into an object stream.
func buildPDF(header string, objs map[int]xrefEntry) []byte {
	var buf bytes.Buffer
	buf.WriteString(header + "\n")
	size := 0
	ids := make([]int, 0, len(objs))
	for id := range objs {
		ids = append(ids, id)
		if id >= size {
			size = id + 1
		}
	}
	sort.Ints(ids)
	offsets := map[int]int{}
	for _, id := range ids {
		if objs[id].body == "" {
			continue
		}
		offsets[id] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, objs[id].body)
	}
	xrefID := size
	size++
	offsets[xrefID] = buf.Len()

	var data bytes.Buffer
	for id := 0; id < size; id++ {
		entry := make([]byte, 7)
		if off, ok := offsets[id]; ok {
			entry[0] = 1
			binary.BigEndian.PutUint32(entry[1:5], uint32(off))
		} else if e, ok := objs[id]; ok {
			entry[0] = 2
			binary.BigEndian.PutUint32(entry[1:5], uint32(e.strm))
			binary.BigEndian.PutUint16(entry[5:7], uint16(e.idx))
		}
		data.Write(entry)
	}
	fmt.Fprintf(&buf, "%d 0 obj\n<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d >>\nstream\n", xrefID, size, data.Len())
	buf.Write(data.Bytes())
	fmt.Fprintf(&buf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", offsets[xrefID])
	return buf.Bytes()
}

func objStm(extra string, objs ...string) string {
	var hdr, body strings.Builder
	for _, o := range objs {
		id, obj, _ := strings.Cut(o, " ")
		fmt.Fprintf(&hdr, "%s %d ", id, body.Len())
		body.WriteString(obj + " ")
	}
	content := hdr.String() + body.String()
	return fmt.Sprintf("<< /Type /ObjStm /N %d /First %d%s /Length %d >>\nstream\n%s\nendstream",
		len(objs), hdr.Len(), extra, len(content), content)
}

// The bugs these tests cover are infinite loops, so a regression must fail
// rather than hang the test run.
func withTimeout(t *testing.T, f func()) (panicked interface{}) {
	t.Helper()
	done := make(chan interface{}, 1)
	go func() {
		defer func() { done <- recover() }()
		f()
	}()
	select {
	case p := <-done:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("did not return: infinite loop")
		return nil
	}
}

func TestNewReaderHeaderVersions(t *testing.T) {
	for _, tc := range []struct {
		header string
		ok     bool
	}{
		{"%PDF-1.0", true},
		{"%PDF-1.7", true},
		{"%PDF-2.0", true},
		{"%PDF-1.8", false},
		{"%PDF-3.0", false},
	} {
		data := buildPDF(tc.header, map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
		r, err := NewReader(bytes.NewReader(data), int64(len(data)))
		if !tc.ok {
			if err == nil || !strings.Contains(err.Error(), "invalid header") {
				t.Errorf("%s: err = %v, want invalid header", tc.header, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.header, err)
		}
		if got := r.Trailer().Key("Root").Key("Type").Name(); got != "Catalog" {
			t.Errorf("%s: Root Type = %q, want Catalog", tc.header, got)
		}
	}
}

func TestResolveFollowsExtends(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /A 3 0 R /B 4 0 R >>"},
		2: {body: objStm(" /Extends 5 0 R", "3 (in first)")},
		3: {strm: 2, idx: 0},
		4: {strm: 2, idx: 0},
		5: {body: objStm("", "4 (in extended)")},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	root := r.Trailer().Key("Root")
	if got := root.Key("A").RawString(); got != "in first" {
		t.Errorf("A = %q, want %q", got, "in first")
	}
	if got := root.Key("B").RawString(); got != "in extended" {
		t.Errorf("B = %q, want %q", got, "in extended")
	}
}

func TestResolveStopsOnExtendsLoop(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /Missing 4 0 R >>"},
		2: {body: objStm(" /Extends 2 0 R", "3 (x)")},
		3: {strm: 2, idx: 0},
		4: {strm: 2, idx: 1},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	p := withTimeout(t, func() { r.Trailer().Key("Root").Key("Missing") })
	if p == nil || !strings.Contains(fmt.Sprint(p), "/Extends loop") {
		t.Fatalf("panic = %v, want /Extends loop", p)
	}
}

func TestResolveStopsOnSelfNestedObjectStream(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /A 3 0 R >>"},
		2: {strm: 2, idx: 0},
		3: {strm: 2, idx: 1},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	p := withTimeout(t, func() { r.Trailer().Key("Root").Key("A") })
	if p == nil || !strings.Contains(fmt.Sprint(p), "nested object streams") {
		t.Fatalf("panic = %v, want nested object streams error", p)
	}
}

func TestResolveStopsOnHeaderReferenceIntoSameStream(t *testing.T) {
	for _, key := range []string{"N", "Length"} {
		t.Run(key, func(t *testing.T) {
			strm := objStm("", "2 1")
			if key == "N" {
				strm = strings.Replace(strm, "/N 1", "/N 2 0 R", 1)
			} else {
				strm = strings.Replace(strm, "/Length ", "/Length 2 0 R /OldLength ", 1)
			}
			data := buildPDF("%PDF-1.7", map[int]xrefEntry{
				1: {body: "<< /Type /Catalog /A 2 0 R >>"},
				2: {strm: 3, idx: 0},
				3: {body: strm},
			})
			r, err := NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			p := withTimeout(t, func() { r.Trailer().Key("Root").Key("A") })
			if p == nil || !strings.Contains(fmt.Sprint(p), "nested object streams") {
				t.Fatalf("panic = %v, want nested object streams error", p)
			}
		})
	}
}

func TestResolveAllowsIndirectHeaderValues(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /A 2 0 R >>"},
		2: {strm: 3, idx: 0},
		3: {body: strings.Replace(objStm("", "2 (found)"), "/N 1", "/N 4 0 R", 1)},
		4: {body: "1"},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Trailer().Key("Root").Key("A").RawString(); got != "found" {
		t.Fatalf("A = %q, want %q", got, "found")
	}
}

func TestNewReaderStopsOnPrevLoop(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	catalog := buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog >>\nendobj\n")
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 2\n0000000000 65535 f \n%010d 00000 n \n", catalog)
	fmt.Fprintf(&buf, "trailer\n<< /Size 2 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", xref, xref)
	data := buf.Bytes()

	var err error
	if p := withTimeout(t, func() { _, err = NewReader(bytes.NewReader(data), int64(len(data))) }); p != nil {
		t.Fatalf("panic: %v", p)
	}
	if err == nil || !strings.Contains(err.Error(), "Prev loop") {
		t.Fatalf("err = %v, want Prev loop", err)
	}
}

func TestPageStopsOnKidsCycle(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /Pages 2 0 R >>"},
		2: {body: "<< /Type /Pages /Count 5 /Kids [2 0 R] >>"},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var page Page
	if p := withTimeout(t, func() { page = r.Page(1) }); p != nil {
		t.Fatalf("panic: %v", p)
	}
	if !page.V.IsNull() {
		t.Fatalf("Page(1) = %v, want null", page.V)
	}
}

func TestResourcesStopsOnParentCycle(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /Pages 2 0 R >>"},
		2: {body: "<< /Type /Pages /Count 1 /Kids [3 0 R] >>"},
		3: {body: "<< /Type /Page /Parent 3 0 R >>"},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var res Value
	if p := withTimeout(t, func() { res = r.Page(1).Resources() }); p != nil {
		t.Fatalf("panic: %v", p)
	}
	if !res.IsNull() {
		t.Fatalf("Resources = %v, want null", res)
	}
}

func TestResolveAllowsHeaderReferenceIntoAnotherStream(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /A 2 0 R >>"},
		2: {strm: 3, idx: 0},
		3: {body: strings.Replace(objStm("", "2 (x)"), "/N 1", "/N 4 0 R", 1)},
		4: {strm: 5, idx: 0},
		5: {body: objStm("", "4 1")},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Trailer().Key("Root").Key("A").RawString(); got != "x" {
		t.Fatalf("A = %q, want %q", got, "x")
	}
}

func TestResolveRejectsHeaderReferencesNestedTwice(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /A 2 0 R >>"},
		2: {strm: 3, idx: 0},
		3: {body: strings.Replace(objStm("", "2 (x)"), "/N 1", "/N 4 0 R", 1)},
		4: {strm: 5, idx: 0},
		5: {body: strings.Replace(objStm("", "4 1"), "/N 1", "/N 6 0 R", 1)},
		6: {strm: 7, idx: 0},
		7: {body: objStm("", "6 1")},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	p := withTimeout(t, func() { r.Trailer().Key("Root").Key("A") })
	if p == nil || !strings.Contains(fmt.Sprint(p), "nested object streams") {
		t.Fatalf("panic = %v, want nested object streams error", p)
	}
}

func TestResolveStopsAtEndOfObjectStreamHeader(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /Missing 4 0 R >>"},
		2: {body: strings.Replace(objStm("", "3 (x)"), "/N 1", "/N 1000000000000", 1)},
		3: {strm: 2, idx: 0},
		4: {strm: 2, idx: 1},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	p := withTimeout(t, func() { r.Trailer().Key("Root").Key("Missing") })
	if p == nil || !strings.Contains(fmt.Sprint(p), "cannot find object") {
		t.Fatalf("panic = %v, want cannot find object", p)
	}
}

func TestNumPageCountsRealPages(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{
		1: {body: "<< /Type /Catalog /Pages 2 0 R >>"},
		2: {body: "<< /Type /Pages /Count 2000000000 /Kids [3 0 R 3 0 R] >>"},
		3: {body: "<< /Type /Page /Parent 2 0 R >>"},
	})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.NumPage(); got != 2 {
		t.Fatalf("NumPage = %d, want 2", got)
	}
}

// A sparse xref subsection makes the xref table as long as the file says,
// so it can't bound a walk.
func TestPageWalksIgnoreDeclaredXrefSize(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	off1 := buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	off2 := buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Count 1000000 /Kids [2 0 R] >>\nendobj\n")
	x := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 3\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n199999 1\n0000000000 65535 f \n", off1, off2)
	fmt.Fprintf(&buf, "trailer\n<< /Size 200000 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", x)
	data := buf.Bytes()
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if p := withTimeout(t, func() {
		for i := 1; i <= 3; i++ {
			r.Page(i)
		}
		if n := r.NumPage(); n != 0 {
			t.Errorf("NumPage = %d, want 0", n)
		}
	}); p != nil {
		t.Fatalf("panic: %v", p)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("took %v", d)
	}
}

func TestSetDeadlineStopsReads(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	r.SetDeadline(time.Now().Add(-time.Second))
	p := withTimeout(t, func() { r.Trailer().Key("Root") })
	if p != ErrDeadline {
		t.Fatalf("panic = %v, want ErrDeadline", p)
	}
}

func TestReadHexStringOddDigits(t *testing.T) {
	for in, want := range map[string]string{"<414>": "A@", "<4 1 4>": "A@", "<41>": "A"} {
		if got := newBuffer(strings.NewReader(in), 0).readToken(); got != want {
			t.Errorf("%s = %q, want %q", in, got, want)
		}
	}
}

func TestCmapDecodeBFRangeArrayAcrossLowByte(t *testing.T) {
	dst := make(array, 0x102)
	for i := range dst {
		dst[i] = "\x00?"
	}
	dst[0x101] = "\x00Z"
	m := &cmap{
		bfrange: []bfrange{{lo: "\x00\x00", hi: "\x01\x01", dst: Value{data: dst}}},
	}
	m.space[1] = []byteRange{{low: "\x00\x00", high: "\xff\xff"}}

	if got, want := m.Decode("\x01\x01"), "Z"; got != want {
		t.Fatalf("Decode = %q, want %q", got, want)
	}
}

func TestInterpretChecksDeadline(t *testing.T) {
	data := buildContentPDF(strings.Repeat("q Q ", 2000))
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	strm := r.Page(1).V.Key("Contents")
	ops := 0
	p := withTimeout(t, func() {
		Interpret(strm, func(*Stack, string) {
			ops++
			r.SetDeadline(time.Now().Add(-time.Second))
		})
	})
	if p != ErrDeadline {
		t.Fatalf("panic = %v, want ErrDeadline", p)
	}
	if ops >= 4000 {
		t.Fatalf("ran all %d operators before stopping", ops)
	}
}

func TestGetPlainTextPassesDeadlineOn(t *testing.T) {
	data := buildContentPDF("BT (hello) Tj ET")
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	page := r.Page(1)
	r.SetDeadline(time.Now().Add(-time.Second))
	p := withTimeout(t, func() { _, _ = page.GetPlainText(nil) })
	if p != ErrDeadline {
		t.Fatalf("panic = %v, want ErrDeadline", p)
	}
}

func TestInterpretChecksDeadlineInsideALongToken(t *testing.T) {
	data := buildContentPDF("q " + strings.Repeat(" ", 100000) + "Q")
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	strm := r.Page(1).V.Key("Contents")
	var ops []string
	p := withTimeout(t, func() {
		Interpret(strm, func(_ *Stack, op string) {
			ops = append(ops, op)
			r.SetDeadline(time.Now().Add(-time.Second))
		})
	})
	if p != ErrDeadline {
		t.Fatalf("panic = %v, want ErrDeadline", p)
	}
	if len(ops) != 1 {
		t.Fatalf("ops = %v, want only q before stopping", ops)
	}
}

// allocated returns the bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestNewReaderCapsDeclaredXrefStreamSize(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	data = bytes.Replace(data, []byte("/Size 3 /W"), []byte("/Size 10000000 /W"), 1)
	if !bytes.Contains(data, []byte("/Size 10000000")) {
		t.Fatal("fixture: /Size not replaced")
	}
	// The stream holds 3 entries, not 10000000, so NewReader fails with EOF
	// either way; what matters is that it fails before reserving the table.
	n := allocated(func() { _, _ = NewReader(bytes.NewReader(data), int64(len(data))) })
	if n > 4<<20 {
		t.Fatalf("allocated %d bytes for a %d-byte file", n, len(data))
	}
}

// A file cut from a larger document can keep its numbering, so a small file
// may use high object numbers.
func TestNewReaderKeepsHighObjectNumbers(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	off := buf.Len()
	buf.WriteString("100000 0 obj\n<< /Type /Catalog >>\nendobj\n")
	x := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 1\n0000000000 65535 f \n100000 1\n%010d 00000 n \n", off)
	fmt.Fprintf(&buf, "trailer\n<< /Size 100001 /Root 100000 0 R >>\nstartxref\n%d\n%%%%EOF\n", x)
	data := buf.Bytes()
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if r.Trailer().Key("Root").Key("Type").Name() != "Catalog" {
		t.Fatal("Root not readable")
	}
}

func TestNewReaderSkipsXrefStreamNumbersPastMax(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	data = bytes.Replace(data, []byte("/W [1 4 2]"), []byte("/Index [0 2 10000000 1] /W [1 4 2]"), 1)
	if !bytes.Contains(data, []byte("/Index")) {
		t.Fatal("fixture: /Index not added")
	}
	var r *Reader
	var err error
	n := allocated(func() { r, err = NewReader(bytes.NewReader(data), int64(len(data))) })
	if err != nil {
		t.Fatal(err)
	}
	if n > 4<<20 {
		t.Fatalf("allocated %d bytes for a %d-byte file", n, len(data))
	}
	if r.Trailer().Key("Root").Key("Type").Name() != "Catalog" {
		t.Fatal("Root not readable")
	}
}

func TestNewReaderSkipsXrefTableNumbersPastMax(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	off := buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog >>\nendobj\n")
	x := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 2\n0000000000 65535 f \n%010d 00000 n \n10000000 1\n%010d 00000 n \n", off, off)
	fmt.Fprintf(&buf, "trailer\n<< /Size 2 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", x)
	data := buf.Bytes()
	var r *Reader
	var err error
	n := allocated(func() { r, err = NewReader(bytes.NewReader(data), int64(len(data))) })
	if err != nil {
		t.Fatal(err)
	}
	if n > 4<<20 {
		t.Fatalf("allocated %d bytes for a %d-byte file", n, len(data))
	}
	if r.Trailer().Key("Root").Key("Type").Name() != "Catalog" {
		t.Fatal("Root not readable")
	}
}

func TestNewReaderRejectsWideXrefStreamW(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	data = bytes.Replace(data, []byte("/W [1 4 2]"), []byte("/W [1 400000000 2]"), 1)
	if !bytes.Contains(data, []byte("400000000")) {
		t.Fatal("fixture: /W not replaced")
	}
	var err error
	n := allocated(func() { _, err = NewReader(bytes.NewReader(data), int64(len(data))) })
	if err == nil || !strings.Contains(err.Error(), "invalid W array") {
		t.Fatalf("err = %v, want invalid W array", err)
	}
	if n > 4<<20 {
		t.Fatalf("allocated %d bytes for a %d-byte file", n, len(data))
	}
}

func TestNewReaderRejectsZeroWidthXrefStream(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	data = bytes.Replace(data, []byte("/W [1 4 2]"), []byte("/Index [0 4000000000000000000] /W [0 0 0]"), 1)
	if !bytes.Contains(data, []byte("/W [0 0 0]")) {
		t.Fatal("fixture: /W not replaced")
	}
	var err error
	if p := withTimeout(t, func() { _, err = NewReader(bytes.NewReader(data), int64(len(data))) }); p != nil {
		t.Fatalf("panic: %v", p)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid W array") {
		t.Fatalf("err = %v, want invalid W array", err)
	}
}

func TestNewReaderRejectsNegativeTrailerSize(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	off := buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog >>\nendobj\n")
	x := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 2\n0000000000 65535 f \n%010d 00000 n \n", off)
	fmt.Fprintf(&buf, "trailer\n<< /Size -1 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", x)
	data := buf.Bytes()
	_, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err == nil || !strings.Contains(err.Error(), "invalid /Size") {
		t.Fatalf("err = %v, want invalid /Size", err)
	}
}

func TestNewReaderDeadlineCoversXref(t *testing.T) {
	data := buildPDF("%PDF-1.7", map[int]xrefEntry{1: {body: "<< /Type /Catalog >>"}})
	_, err := NewReaderDeadline(bytes.NewReader(data), int64(len(data)), time.Now().Add(-time.Second))
	if err != ErrDeadline {
		t.Fatalf("err = %v, want ErrDeadline", err)
	}
	r, err := NewReaderDeadline(bytes.NewReader(data), int64(len(data)), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if r.Trailer().Key("Root").Key("Type").Name() != "Catalog" {
		t.Fatal("Root not readable")
	}
}
