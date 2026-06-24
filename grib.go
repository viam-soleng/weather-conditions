package weatherconditions

// GRIB2 decoder, lifted from github.com/erh/viam-chartplotter's weather
// package and trimmed to what NOAA GFS 0.25° needs:
//   - Section 3 grid template 0 (regular lat/lon)
//   - Section 5 data representation templates 0 (simple), 2 and 3
//     (complex packing, with optional spatial differencing — what NOMADS
//     publishes modern GFS in)
//
// The ECMWF CCSDS/AEC path (template 5.42) and the HRRR Lambert path are
// intentionally omitted: this module only ever talks to NOMADS GFS.

import (
	"encoding/binary"
	"fmt"
	"math"
)

// windHeader matches the GRIB-as-JSON header shape; we keep the grid
// geometry fields (Nx/Ny, Lo1/La1, Dx/Dy, ScanMode) because that's what
// lets us resolve a (lat, lon) to a grid cell.
type windHeader struct {
	Discipline        int
	Center            int
	RefTime           string
	ForecastTime      int
	ParameterCategory int
	ParameterNumber   int
	Surface1Type      int
	Surface1Value     float64
	Nx                int
	Ny                int
	Lo1               float64
	La1               float64
	Lo2               float64
	La2               float64
	Dx                float64
	Dy                float64
	ScanMode          int
}

// gribRecord is one decoded GRIB2 message: its identification header plus
// the flat row-major data grid.
type gribRecord struct {
	Header windHeader
	Data   []float64
}

// gribMessageFilter is called with the parameter identification fields of
// a GRIB2 message so the caller can skip the (expensive) value unpacking
// for messages it doesn't care about. Returns true to keep, false to skip.
type gribMessageFilter func(discipline, paramCat, paramNum, surfType int, surfValue float64) bool

// parseGRIBMessage parses one GRIB2 message starting at b[0] and returns
// the total bytes consumed plus the decoded record (nil if the message
// isn't wanted by the filter or uses an unsupported template). Returns an
// error only for malformed input.
func parseGRIBMessage(b []byte, forecastHour int, want gribMessageFilter) (int, *gribRecord, error) {
	if len(b) < 16 || string(b[:4]) != "GRIB" {
		return 0, nil, fmt.Errorf("missing GRIB magic")
	}
	discipline := int(b[6])
	edition := int(b[7])
	if edition != 2 {
		return 0, nil, fmt.Errorf("only GRIB2 supported, got edition %d", edition)
	}
	totalLen := int(binary.BigEndian.Uint64(b[8:16]))
	if totalLen <= 0 || totalLen > len(b) {
		return 0, nil, fmt.Errorf("bogus message length %d (have %d)", totalLen, len(b))
	}
	if string(b[totalLen-4:totalLen]) != "7777" {
		return 0, nil, fmt.Errorf("missing 7777 terminator")
	}

	var (
		center                    int
		paramCat, paramNum        int
		surfType                  int
		surfValue                 float64
		nx, ny                    int
		lo1, la1, lo2, la2        float64
		dx, dy                    float64
		scanMode                  int
		refValue                  float32
		binaryScale, decimalScale int
		bitsPerValue              int
		dataValuesCount           int
		packedData                []byte
		dataTemplate              int
		gridTemplate              int
		haveBitmap                bool
		// Template 5.2 / 5.3 (complex packing) extras.
		numGroups              int
		groupWidthRef          int
		groupWidthBits         int
		groupLengthRef         int
		groupLengthIncrement   int
		groupLengthLast        int
		groupLengthBits        int
		spatialDiffOrder       int
		spatialDiffExtraOctets int
	)

	off := 16
	for off < totalLen-4 {
		secLen := int(binary.BigEndian.Uint32(b[off : off+4]))
		secNum := int(b[off+4])
		s := b[off : off+secLen]
		switch secNum {
		case 1: // Identification
			center = int(binary.BigEndian.Uint16(s[5:7]))
		case 3: // Grid Definition
			gridTemplate = int(binary.BigEndian.Uint16(s[12:14]))
			dataValuesCount = int(binary.BigEndian.Uint32(s[6:10]))
			if gridTemplate != 0 {
				return 0, nil, fmt.Errorf("grid template %d not supported (need 0/regular_ll)", gridTemplate)
			}
			// Template 3.0 layout (offsets 0-indexed into section body):
			//   31-34: Ni (Nx)   35-38: Nj (Ny)
			//   47-50: La1 (×1e6) 51-54: Lo1 (×1e6)
			//   56-59: La2 (×1e6) 60-63: Lo2 (×1e6)
			//   64-67: Di (Dx)    68-71: Dj (Dy)   72: scan mode
			nx = int(binary.BigEndian.Uint32(s[30:34]))
			ny = int(binary.BigEndian.Uint32(s[34:38]))
			la1 = signedUint32(binary.BigEndian.Uint32(s[46:50])) / 1e6
			lo1 = signedUint32(binary.BigEndian.Uint32(s[50:54])) / 1e6
			la2 = signedUint32(binary.BigEndian.Uint32(s[55:59])) / 1e6
			lo2 = signedUint32(binary.BigEndian.Uint32(s[59:63])) / 1e6
			dx = signedUint32(binary.BigEndian.Uint32(s[63:67])) / 1e6
			dy = signedUint32(binary.BigEndian.Uint32(s[67:71])) / 1e6
			scanMode = int(s[71])
		case 4: // Product Definition
			//   9: parameter category   10: parameter number
			//   22: surface 1 type      23: scale factor   24-27: scaled value
			paramCat = int(s[9])
			paramNum = int(s[10])
			surfType = int(s[22])
			surfScale := signedInt8(s[23])
			surfScaled := int(binary.BigEndian.Uint32(s[24:28]))
			surfValue = float64(surfScaled) * math.Pow10(-surfScale)
		case 5: // Data Representation
			dataTemplate = int(binary.BigEndian.Uint16(s[9:11]))
			refValue = math.Float32frombits(binary.BigEndian.Uint32(s[11:15]))
			binaryScale = signedInt16(binary.BigEndian.Uint16(s[15:17]))
			decimalScale = signedInt16(binary.BigEndian.Uint16(s[17:19]))
			bitsPerValue = int(s[19])
			switch dataTemplate {
			case 0:
				// Simple packing — no extra fields.
			case 2, 3:
				// Complex packing (2) and complex + spatial differencing (3).
				// NOMADS uses 3 for modern GFS.
				numGroups = int(binary.BigEndian.Uint32(s[31:35]))
				groupWidthRef = int(s[35])
				groupWidthBits = int(s[36])
				groupLengthRef = int(binary.BigEndian.Uint32(s[37:41]))
				groupLengthIncrement = int(s[41])
				groupLengthLast = int(binary.BigEndian.Uint32(s[42:46]))
				groupLengthBits = int(s[46])
				if dataTemplate == 3 {
					spatialDiffOrder = int(s[47])
					spatialDiffExtraOctets = int(s[48])
				}
			default:
				return totalLen, nil, nil // unsupported template (JPEG2000, CCSDS, …)
			}
		case 6: // Bit Map
			haveBitmap = s[5] != 0xFF
			if haveBitmap {
				return totalLen, nil, nil // unsupported for now
			}
		case 7: // Data
			packedData = s[5:]
		}
		off += secLen
		if secLen <= 0 {
			return 0, nil, fmt.Errorf("zero-length section at %d", off)
		}
	}

	// Skip value unpacking for parameters the caller doesn't want.
	if want != nil && !want(discipline, paramCat, paramNum, surfType, surfValue) {
		return totalLen, nil, nil
	}

	if dataValuesCount == 0 {
		dataValuesCount = nx * ny
	}
	var values []float64
	var err error
	switch dataTemplate {
	case 0:
		values, err = unpackSimple(packedData, refValue, binaryScale, decimalScale, bitsPerValue, dataValuesCount)
	case 2, 3:
		values, err = unpackComplex(packedData, refValue, binaryScale, decimalScale, bitsPerValue,
			numGroups, groupWidthRef, groupWidthBits,
			groupLengthRef, groupLengthIncrement, groupLengthLast, groupLengthBits,
			spatialDiffOrder, spatialDiffExtraOctets, dataValuesCount)
	default:
		return totalLen, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("unpack template %d: %w", dataTemplate, err)
	}

	rec := &gribRecord{
		Header: windHeader{
			Discipline:        discipline,
			Center:            center,
			ForecastTime:      forecastHour,
			ParameterCategory: paramCat,
			ParameterNumber:   paramNum,
			Surface1Type:      surfType,
			Surface1Value:     surfValue,
			Nx:                nx,
			Ny:                ny,
			Lo1:               lo1,
			La1:               la1,
			Lo2:               lo2,
			La2:               la2,
			Dx:                dx,
			Dy:                dy,
			ScanMode:          scanMode,
		},
		Data: values,
	}
	return totalLen, rec, nil
}

// signedUint32 decodes GRIB2's "sign + magnitude" 32-bit value: high bit
// is sign, low 31 bits are magnitude.
func signedUint32(u uint32) float64 {
	if u&0x80000000 != 0 {
		return -float64(u & 0x7FFFFFFF)
	}
	return float64(u)
}

func signedInt8(u uint8) int {
	if u&0x80 != 0 {
		return -int(u & 0x7F)
	}
	return int(u)
}

func signedInt16(u uint16) int {
	if u&0x8000 != 0 {
		return -int(u & 0x7FFF)
	}
	return int(u)
}

// unpackComplex implements GRIB2 data representation template 5.2 / 5.3
// (complex packing, with optional first/second-order spatial differencing).
// This is what NOMADS publishes GFS in.
func unpackComplex(
	packed []byte,
	ref float32,
	binaryScale, decimalScale, bitsPerValue,
	numGroups, gwRef, gwBits int,
	glRef, glIncr, glLast, glBits,
	spatialOrder, extraOctets, nValues int,
) ([]float64, error) {
	br := newBitReader(packed)

	// Spatial-diff descriptors (only present for template 3).
	firstVals := make([]int, spatialOrder)
	var overallMin int
	if spatialOrder > 0 && extraOctets > 0 {
		bits := extraOctets * 8
		for i := 0; i < spatialOrder; i++ {
			firstVals[i] = signedFromBits(br.read(bits), bits)
		}
		overallMin = signedFromBits(br.read(bits), bits)
		br.align()
	}

	groupRef := make([]int, numGroups)
	for i := 0; i < numGroups; i++ {
		groupRef[i] = int(br.read(bitsPerValue))
	}
	br.align()
	groupWidth := make([]int, numGroups)
	for i := 0; i < numGroups; i++ {
		groupWidth[i] = int(br.read(gwBits)) + gwRef
	}
	br.align()
	groupLength := make([]int, numGroups)
	for i := 0; i < numGroups; i++ {
		groupLength[i] = glRef + int(br.read(glBits))*glIncr
	}
	if numGroups > 0 {
		groupLength[numGroups-1] = glLast
	}
	br.align()

	raw := make([]int, 0, nValues)
	for i := 0; i < numGroups; i++ {
		w := groupWidth[i]
		l := groupLength[i]
		r := groupRef[i]
		for j := 0; j < l; j++ {
			var v int
			if w == 0 {
				v = r
			} else {
				v = r + int(br.read(w))
			}
			raw = append(raw, v)
		}
	}
	if len(raw) > nValues {
		raw = raw[:nValues]
	}
	if br.err != nil {
		return nil, br.err
	}

	// Undo spatial differencing.
	if spatialOrder > 0 {
		for i := 0; i < spatialOrder && i < len(raw); i++ {
			raw[i] = firstVals[i]
		}
		switch spatialOrder {
		case 1:
			for i := spatialOrder; i < len(raw); i++ {
				raw[i] = raw[i] + overallMin + raw[i-1]
			}
		case 2:
			for i := spatialOrder; i < len(raw); i++ {
				raw[i] = raw[i] + overallMin + 2*raw[i-1] - raw[i-2]
			}
		default:
			return nil, fmt.Errorf("spatial differencing order %d not supported", spatialOrder)
		}
	}

	scaleBin := math.Pow(2, float64(binaryScale))
	scaleDec := math.Pow10(-decimalScale)
	out := make([]float64, len(raw))
	for i, x := range raw {
		out[i] = (float64(ref) + float64(x)*scaleBin) * scaleDec
	}
	return out, nil
}

// bitReader pulls big-endian bit fields out of a byte stream, with
// byte-alignment between distinct blocks (template 7.2 / 7.3).
type bitReader struct {
	b      []byte
	bp     int
	buf    uint64
	bufLen uint
	err    error
}

func newBitReader(b []byte) *bitReader { return &bitReader{b: b} }

func (r *bitReader) read(nBits int) uint64 {
	if r.err != nil || nBits == 0 {
		return 0
	}
	if nBits < 0 || nBits > 64 {
		r.err = fmt.Errorf("bitReader: bad nBits %d", nBits)
		return 0
	}
	for r.bufLen < uint(nBits) {
		if r.bp >= len(r.b) {
			r.err = fmt.Errorf("bitReader: ran out of bytes at bp=%d", r.bp)
			return 0
		}
		r.buf = (r.buf << 8) | uint64(r.b[r.bp])
		r.bp++
		r.bufLen += 8
	}
	shift := r.bufLen - uint(nBits)
	mask := uint64(1)<<uint(nBits) - 1
	v := (r.buf >> shift) & mask
	r.bufLen -= uint(nBits)
	r.buf &= (uint64(1) << r.bufLen) - 1
	return v
}

func (r *bitReader) align() {
	r.buf = 0
	r.bufLen = 0
}

// signedFromBits decodes a sign+magnitude bit field of arbitrary width.
func signedFromBits(u uint64, bits int) int {
	if bits <= 0 {
		return 0
	}
	signBit := uint64(1) << uint(bits-1)
	if u&signBit != 0 {
		return -int(u &^ signBit)
	}
	return int(u)
}

// unpackSimple implements GRIB2 data representation template 5.0 (simple
// packing): value = (R + X·2^E)·10^-D.
func unpackSimple(packed []byte, ref float32, binaryScale, decimalScale, bitsPerValue, n int) ([]float64, error) {
	out := make([]float64, n)
	if bitsPerValue == 0 {
		v := float64(ref)
		for i := range out {
			out[i] = v
		}
		return out, nil
	}
	scaleBin := math.Pow(2, float64(binaryScale))
	scaleDec := math.Pow10(-decimalScale)
	mask := uint64(1)<<uint(bitsPerValue) - 1

	var bitBuf uint64
	var bitsInBuf uint
	bp := 0
	for i := 0; i < n; i++ {
		for bitsInBuf < uint(bitsPerValue) {
			if bp >= len(packed) {
				return nil, fmt.Errorf("simple unpack: ran out of bytes (i=%d/%d)", i, n)
			}
			bitBuf = (bitBuf << 8) | uint64(packed[bp])
			bp++
			bitsInBuf += 8
		}
		shift := bitsInBuf - uint(bitsPerValue)
		x := (bitBuf >> shift) & mask
		bitsInBuf -= uint(bitsPerValue)
		bitBuf &= (1 << bitsInBuf) - 1
		out[i] = (float64(ref) + float64(x)*scaleBin) * scaleDec
	}
	return out, nil
}
