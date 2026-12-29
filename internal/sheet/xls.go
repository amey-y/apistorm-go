package sheet

import (
	"encoding/binary"
	"io"
	"math"
	"os"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// The XLS writer produces a BIFF8 workbook inside an OLE2 container (MS-XLS and MS-CFB).
// The workbook must list all text before the cells, so both are collected separately and
// joined on Close.

const (
	recMax    = 8224    // largest BIFF8 record body
	spillSize = 4 << 20 // each buffer moves to disk beyond this
	sector    = 512
	endChain  = 0xFFFFFFFE
	freeSect  = 0xFFFFFFFF
	fatSect   = 0xFFFFFFFD
	difSect   = 0xFFFFFFFC
)

var le = binary.LittleEndian

// spool is an append-only buffer that spills to a temporary file when it grows.
type spool struct {
	dir  string
	buf  []byte
	file *os.File
	size int64
}

func (s *spool) write(b []byte) error {
	s.buf = append(s.buf, b...)
	s.size += int64(len(b))
	if len(s.buf) < spillSize {
		return nil
	}
	if s.file == nil {
		f, err := os.CreateTemp(s.dir, ".xls-*")
		if err != nil {
			return err
		}
		os.Remove(f.Name()) // the open handle keeps it usable and nothing is left behind
		s.file = f
	}
	_, err := s.file.Write(s.buf)
	s.buf = s.buf[:0]
	return err
}

func (s *spool) patch(off int64, b []byte) error {
	flushed := s.size - int64(len(s.buf))
	if off >= flushed {
		copy(s.buf[off-flushed:], b)
		return nil
	}
	_, err := s.file.WriteAt(b, off)
	return err
}

func (s *spool) copyTo(w io.Writer) error {
	if s.file != nil {
		if _, err := s.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.Copy(w, s.file); err != nil {
			return err
		}
	}
	_, err := w.Write(s.buf)
	return err
}

func (s *spool) close() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
}

func record(dst []byte, id uint16, body []byte) []byte {
	dst = le.AppendUint16(dst, id)
	dst = le.AppendUint16(dst, uint16(len(body)))
	return append(dst, body...)
}

type xlsWriter struct {
	out     io.Writer
	cells   spool // cell records
	text    spool // SST and CONTINUE records
	rec     []byte
	recID   uint16
	total   uint32 // string cells
	unique  uint32 // strings stored
	index   map[string]uint32
	row     uint16
	rows    int
	columns int
	xf      uint16
	numeric bool
	u16     []uint16
	raw     []byte
	line    []byte
}

const (
	xfText = 15 + iota
	xfHead
	xfNumber
)

func newXLS(w io.Writer, o Options) (Writer, error) {
	x := &xlsWriter{out: w, recID: 0x00FC, index: map[string]uint32{}, columns: max(1, o.Columns), xf: xfText, numeric: o.Numeric}
	x.cells.dir, x.text.dir = o.TempDir, o.TempDir
	x.rec = make([]byte, 8, recMax) // counts, filled in on Close
	if o.Headers != nil {
		x.xf, x.numeric = xfHead, false
		err := x.Write(toBytes(o.Headers))
		x.xf, x.numeric = xfText, o.Numeric
		return x, err
	}
	return x, nil
}

func (x *xlsWriter) Write(cells [][]byte) error {
	x.line = x.line[:0]
	for i, c := range cells {
		if len(c) == 0 {
			continue
		}
		var body [14]byte
		le.PutUint16(body[0:], x.row)
		le.PutUint16(body[2:], uint16(i))
		if i == 0 && x.numeric && isNumeric(c) {
			v, _ := strconv.ParseInt(string(c), 10, 64)
			le.PutUint16(body[4:], xfNumber)
			le.PutUint64(body[6:], math.Float64bits(float64(v)))
			x.line = record(x.line, 0x0203, body[:14])
			continue
		}
		id, err := x.str(c, i > 0)
		if err != nil {
			return err
		}
		le.PutUint16(body[4:], x.xf)
		le.PutUint32(body[6:], id)
		x.line = record(x.line, 0x00FD, body[:10])
	}
	x.row++
	x.rows++
	return x.cells.write(x.line)
}

// str adds a string to the shared table. Repeated short values in the extra columns are stored once.
func (x *xlsWriter) str(b []byte, share bool) (uint32, error) {
	x.total++
	share = share && len(b) <= 256
	if share {
		if id, ok := x.index[string(b)]; ok {
			return id, nil
		}
	}
	id := x.unique
	x.unique++
	if share && len(x.index) < 20000 {
		x.index[string(b)] = id
	}
	return id, x.addText(b)
}

func (x *xlsWriter) flushRecord() error {
	x.raw = record(x.raw[:0], x.recID, x.rec)
	x.recID, x.rec = 0x003C, x.rec[:0]
	return x.text.write(x.raw)
}

func (x *xlsWriter) addText(b []byte) error {
	flag, unit, count := byte(0), 1, len(b)
	for _, c := range b {
		if c >= utf8.RuneSelf {
			flag, unit = 1, 2
			break
		}
	}
	data := b
	if flag == 1 {
		x.u16 = x.u16[:0]
		for i := 0; i < len(b); {
			r, n := utf8.DecodeRune(b[i:])
			x.u16 = utf16.AppendRune(x.u16, r)
			i += n
		}
		count = len(x.u16)
		data = x.raw[:0]
		for _, u := range x.u16 {
			data = le.AppendUint16(data, u)
		}
		x.raw = data[:0]
		data = append([]byte(nil), data...) // x.raw is reused by flushRecord
	}
	// The header and first character must share a record. Text may continue in the next one,
	// which then starts by repeating the flag.
	if len(x.rec)+3+unit > recMax {
		if err := x.flushRecord(); err != nil {
			return err
		}
	}
	x.rec = le.AppendUint16(x.rec, uint16(count))
	x.rec = append(x.rec, flag)
	for {
		n := min(len(data), (recMax-len(x.rec))/unit*unit)
		if flag == 1 && n < len(data) && n >= 2 && data[n-1]&0xFC == 0xD8 {
			n -= 2 // keep both halves of an emoji together; some readers require it
		}
		x.rec = append(x.rec, data[:n]...)
		if data = data[n:]; len(data) == 0 {
			return nil
		}
		if err := x.flushRecord(); err != nil {
			return err
		}
		x.rec = append(x.rec, flag)
	}
}

func bof(kind uint16) []byte {
	b := le.AppendUint16(nil, 0x0600)
	b = le.AppendUint16(b, kind)
	b = le.AppendUint16(b, 0x0DBB)
	b = le.AppendUint16(b, 0x07CC)
	b = le.AppendUint32(b, 0x000000C1)
	b = le.AppendUint32(b, 0x00000006)
	return record(nil, 0x0809, b)
}

func font(bold bool) []byte {
	weight := uint16(400)
	if bold {
		weight = 700
	}
	b := le.AppendUint16(nil, 200) // 10 pt
	b = le.AppendUint16(b, 0)
	b = le.AppendUint16(b, 0x7FFF)
	b = le.AppendUint16(b, weight)
	b = append(b, 0, 0, 0, 0, 0, 0, 5, 0)
	return record(nil, 0x0031, append(b, "Arial"...))
}

func xf(font, format, flags uint16, used byte) []byte {
	b := le.AppendUint16(nil, font)
	b = le.AppendUint16(b, format)
	b = le.AppendUint16(b, flags)
	b = append(b, 0x20, 0, 0, used) // bottom aligned
	b = le.AppendUint32(b, 0)
	b = le.AppendUint32(b, 0)
	b = le.AppendUint16(b, 0x20C0) // automatic pattern colours
	return record(nil, 0x00E0, b)
}

// globals returns the workbook records that come before the text table.
func globals(sheetOffset uint32) []byte {
	b := bof(0x0005)
	b = record(b, 0x0042, []byte{0xB0, 0x04}) // UTF-16
	b = record(b, 0x003D, []byte{0, 0, 0, 0, 0x40, 0x38, 0x10, 0x1E, 0x38, 0, 0, 0, 0, 0, 1, 0, 0x58, 0x02})
	b = record(b, 0x0022, []byte{0, 0}) // 1900 dates
	for range 4 {
		b = append(b, font(false)...)
	}
	b = append(b, font(true)...) // index 5; index 4 does not exist in this format
	for i := range 15 {          // the built-in styles every workbook must have
		used := byte(0xF4)
		if i == 0 {
			used = 0
		}
		b = append(b, xf(0, 0, 0xFFF5, used)...)
	}
	b = append(b, xf(0, 49, 1, 0x04)...)            // text
	b = append(b, xf(5, 49, 1, 0x0C)...)            // bold text
	b = append(b, xf(0, 1, 1, 0x04)...)             // whole number
	b = record(b, 0x0293, []byte{0, 0x80, 0, 0xFF}) // "Normal"
	name := "Sheet1"
	s := le.AppendUint32(nil, sheetOffset)
	s = append(s, 0, 0, byte(len(name)), 0)
	return record(b, 0x0085, append(s, name...))
}

func (x *xlsWriter) Close() error {
	defer x.cells.close()
	defer x.text.close()
	if err := x.flushRecord(); err != nil {
		return err
	}
	counts := le.AppendUint32(nil, x.total)
	counts = le.AppendUint32(counts, x.unique)
	if err := x.text.patch(4, counts); err != nil { // 4 = record header
		return err
	}

	eof := record(nil, 0x000A, nil)
	head := bof(0x0010)
	col := []byte{0, 0, 0, 0, 0, 20, 15, 0, 0, 0, 0, 0} // 20 characters wide
	le.PutUint16(col[2:], uint16(x.columns-1))
	head = record(head, 0x007D, col)
	dim := make([]byte, 14)
	le.PutUint32(dim[4:], uint32(x.rows))
	le.PutUint16(dim[10:], uint16(x.columns))
	head = record(head, 0x0200, dim)
	tail := record(nil, 0x023E, []byte{0xB6, 0x06, 0, 0, 0, 0, 0x40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	tail = append(tail, eof...)

	offset := int64(len(globals(0))) + x.text.size + int64(len(eof))
	size := offset + int64(len(head)) + x.cells.size + int64(len(tail))
	return writeOLE(x.out, size, func(w io.Writer) error {
		if _, err := w.Write(globals(uint32(offset))); err != nil {
			return err
		}
		if err := x.text.copyTo(w); err != nil {
			return err
		}
		if _, err := w.Write(append(eof, head...)); err != nil {
			return err
		}
		if err := x.cells.copyTo(w); err != nil {
			return err
		}
		_, err := w.Write(tail)
		return err
	})
}

// writeOLE wraps one "Workbook" stream in a compound file:
// header, stream, directory, FAT, then DIFAT sectors for streams above about 7 MB.
func writeOLE(w io.Writer, size int64, stream func(io.Writer) error) error {
	// Streams under 4096 bytes would need a separate mini-stream, so short ones are padded.
	padded := max(size, 4096)
	padded = (padded + sector - 1) / sector * sector
	data := padded / sector
	const perFAT, perDIFAT, inHeader = sector / 4, sector/4 - 1, 109
	fat, dif := int64(0), int64(0)
	for {
		f := (data + 1 + fat + dif + perFAT - 1) / perFAT
		d := (max(0, f-inHeader) + perDIFAT - 1) / perDIFAT
		if f == fat && d == dif {
			break
		}
		fat, dif = f, d
	}
	dirAt := data
	fatAt := data + 1
	difAt := fatAt + fat

	h := make([]byte, 0, sector)
	h = append(h, 0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1)
	h = append(h, make([]byte, 16)...)
	h = le.AppendUint16(h, 0x003E)
	h = le.AppendUint16(h, 3)
	h = le.AppendUint16(h, 0xFFFE)
	h = le.AppendUint16(h, 9) // 512-byte sectors
	h = le.AppendUint16(h, 6)
	h = append(h, make([]byte, 10)...)
	h = le.AppendUint32(h, uint32(fat))
	h = le.AppendUint32(h, uint32(dirAt))
	h = le.AppendUint32(h, 0)
	h = le.AppendUint32(h, 4096)
	h = le.AppendUint32(h, endChain) // no mini-stream
	h = le.AppendUint32(h, 0)
	if dif > 0 {
		h = le.AppendUint32(h, uint32(difAt))
	} else {
		h = le.AppendUint32(h, endChain)
	}
	h = le.AppendUint32(h, uint32(dif))
	for i := range int64(inHeader) {
		if i < fat {
			h = le.AppendUint32(h, uint32(fatAt+i))
		} else {
			h = le.AppendUint32(h, freeSect)
		}
	}
	if _, err := w.Write(h); err != nil {
		return err
	}
	if err := stream(w); err != nil {
		return err
	}
	if _, err := w.Write(make([]byte, padded-size)); err != nil {
		return err
	}

	dir := make([]byte, 0, sector)
	dir = append(dir, dirEntry("Root Entry", 5, 1, endChain, 0)...)
	dir = append(dir, dirEntry("Workbook", 2, freeSect, 0, uint64(padded))...)
	dir = append(dir, dirEntry("", 0, freeSect, 0, 0)...)
	dir = append(dir, dirEntry("", 0, freeSect, 0, 0)...)
	if _, err := w.Write(dir); err != nil {
		return err
	}

	table := make([]byte, 0, fat*sector)
	for i := range data {
		if i == data-1 {
			table = le.AppendUint32(table, endChain)
		} else {
			table = le.AppendUint32(table, uint32(i+1))
		}
	}
	table = le.AppendUint32(table, endChain) // directory
	for range fat {
		table = le.AppendUint32(table, fatSect)
	}
	for range dif {
		table = le.AppendUint32(table, difSect)
	}
	for int64(len(table)) < fat*sector {
		table = le.AppendUint32(table, freeSect)
	}
	for i := range dif {
		for j := range int64(perDIFAT) {
			if k := inHeader + i*perDIFAT + j; k < fat {
				table = le.AppendUint32(table, uint32(fatAt+k))
			} else {
				table = le.AppendUint32(table, freeSect)
			}
		}
		if i == dif-1 {
			table = le.AppendUint32(table, endChain)
		} else {
			table = le.AppendUint32(table, uint32(difAt+i+1))
		}
	}
	_, err := w.Write(table)
	return err
}

func dirEntry(name string, kind byte, child, start uint32, size uint64) []byte {
	b := make([]byte, 128)
	for i, c := range utf16.Encode([]rune(name)) {
		le.PutUint16(b[i*2:], c)
	}
	if name != "" {
		le.PutUint16(b[64:], uint16(len(name)*2+2))
		b[67] = 1 // black node
	}
	b[66] = kind
	le.PutUint32(b[68:], freeSect)
	le.PutUint32(b[72:], freeSect)
	le.PutUint32(b[76:], child)
	le.PutUint32(b[116:], start)
	le.PutUint64(b[120:], size)
	return b
}
