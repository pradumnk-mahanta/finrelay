package seerr

import (
	"bytes"
	"encoding/binary"
	"sync"
)

const (
	clipWidth       = 256 // 16 macroblocks
	clipHeight      = 144 // 9 macroblocks
	clipMBCols      = clipWidth / 16
	clipMBRows      = clipHeight / 16
	clipFrameCount  = 3
	clipTimescale   = 1000
	clipSampleDelta = 1000 // 1 fps -> 3.0s duration
)

var (
	clipsOnce             sync.Once
	clipRequested         []byte
	clipAlreadyRequested  []byte
	clipFailed            []byte
)

// yuvColor carries BT.601 limited-range Y/Cb/Cr values in [16, 240] (never 0x00).
type yuvColor struct {
	y, cb, cr byte
}

func ensureClips() {
	clipsOnce.Do(func() {
		clipRequested = buildStatusMP4(
			yuvColor{34, 120, 114},  // deep emerald background
			yuvColor{150, 102, 74},  // bright green accent bar
			yuvColor{232, 128, 128}, // off-white text
			"REQUESTED",
			"ON SEERR",
		)
		clipAlreadyRequested = buildStatusMP4(
			yuvColor{32, 148, 116},  // deep slate-blue background
			yuvColor{132, 186, 98},  // bright blue accent bar
			yuvColor{232, 128, 128}, // off-white text
			"ALREADY",
			"REQUESTED",
		)
		clipFailed = buildStatusMP4(
			yuvColor{36, 122, 152},  // deep crimson background
			yuvColor{110, 112, 206}, // bright red accent bar
			yuvColor{232, 128, 128}, // off-white text
			"REQUEST",
			"FAILED",
		)
	})
}

// StatusClipBytes returns the faststart H.264 Baseline MP4 status clip for an outcome.
// Generated purely in Go using lossless H.264 I_PCM macroblocks so no binary blobs or
// external ffmpeg dependency are required. Replaceable with ffmpeg via scripts/generate_seerr_clips.sh.
func StatusClipBytes(outcome RequestOutcome) []byte {
	ensureClips()
	switch outcome {
	case OutcomeRequested:
		return clipRequested
	case OutcomeAlreadyRequested:
		return clipAlreadyRequested
	default:
		return clipFailed
	}
}

func buildStatusMP4(bg, accent, fg yuvColor, line1, line2 string) []byte {
	yPlane, cbPlane, crPlane := renderCardYUV(bg, accent, fg, line1, line2)
	sps := buildSPS()
	pps := buildPPS()
	idr := buildIDRIPCMSlice(yPlane, cbPlane, crPlane)

	// Single AVCC sample (4-byte length prefix + IDR NAL unit).
	var sample bytes.Buffer
	_ = binary.Write(&sample, binary.BigEndian, uint32(len(idr)))
	sample.Write(idr)
	sampleBytes := sample.Bytes()

	ftyp := box("ftyp",
		[]byte("isom"),
		u32(0x00000200),
		[]byte("isomiso2avc1mp41"),
	)

	// Measure moov size with placeholder offsets so moov sits before mdat (faststart).
	placeholders := make([]uint32, clipFrameCount)
	moovPlaceholder := buildMoov(sps, pps, uint32(len(sampleBytes)), placeholders)
	mdatOffset := uint32(len(ftyp) + len(moovPlaceholder) + 8)
	offsets := make([]uint32, clipFrameCount)
	for i := range offsets {
		offsets[i] = mdatOffset
	}
	moov := buildMoov(sps, pps, uint32(len(sampleBytes)), offsets)
	mdat := box("mdat", sampleBytes)

	out := make([]byte, 0, len(ftyp)+len(moov)+len(mdat))
	out = append(out, ftyp...)
	out = append(out, moov...)
	out = append(out, mdat...)
	return out
}

func renderCardYUV(bg, accent, fg yuvColor, line1, line2 string) ([]byte, []byte, []byte) {
	y := make([]byte, clipWidth*clipHeight)
	cb := make([]byte, (clipWidth/2)*(clipHeight/2))
	cr := make([]byte, (clipWidth/2)*(clipHeight/2))

	setPx := func(px, py int, c yuvColor) {
		if px < 0 || px >= clipWidth || py < 0 || py >= clipHeight {
			return
		}
		y[py*clipWidth+px] = c.y
		cx, cy := px/2, py/2
		ci := cy*(clipWidth/2) + cx
		cb[ci] = c.cb
		cr[ci] = c.cr
	}

	for py := 0; py < clipHeight; py++ {
		for px := 0; px < clipWidth; px++ {
			c := bg
			if py < 12 || py >= clipHeight-12 {
				c = accent
			}
			setPx(px, py, c)
		}
	}

	drawCenteredText(setPx, line1, 46, 3, fg)
	drawCenteredText(setPx, line2, 78, 3, fg)
	return y, cb, cr
}

// 5x7 uppercase bitmap glyphs covering the status card vocabulary.
var font5x7 = map[rune][7]byte{
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'D': {0x1E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x1E},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
}

func drawCenteredText(setPx func(x, y int, c yuvColor), text string, topY, scale int, c yuvColor) {
	runes := []rune(text)
	if len(runes) == 0 {
		return
	}
	charW := 6 * scale
	totalW := len(runes)*charW - scale
	startX := (clipWidth - totalW) / 2
	for i, r := range runes {
		glyph, ok := font5x7[r]
		if !ok {
			continue
		}
		gx := startX + i*charW
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for col := 0; col < 5; col++ {
				if (bits>>(4-col))&1 == 1 {
					for dy := 0; dy < scale; dy++ {
						for dx := 0; dx < scale; dx++ {
							setPx(gx+col*scale+dx, topY+row*scale+dy, c)
						}
					}
				}
			}
		}
	}
}

type bitWriter struct {
	buf   []byte
	cur   byte
	count uint8
}

func (bw *bitWriter) writeBit(b uint8) {
	bw.cur = (bw.cur << 1) | (b & 1)
	bw.count++
	if bw.count == 8 {
		bw.buf = append(bw.buf, bw.cur)
		bw.cur = 0
		bw.count = 0
	}
}

func (bw *bitWriter) writeBits(val uint32, n uint8) {
	for i := int(n) - 1; i >= 0; i-- {
		bw.writeBit(uint8((val >> i) & 1))
	}
}

func (bw *bitWriter) writeUE(val uint32) {
	codeNum := val + 1
	bits := uint8(0)
	for tmp := codeNum; tmp > 0; tmp >>= 1 {
		bits++
	}
	for i := uint8(0); i < bits-1; i++ {
		bw.writeBit(0)
	}
	bw.writeBits(codeNum, bits)
}

func (bw *bitWriter) writeSE(val int32) {
	var codeNum uint32
	if val <= 0 {
		codeNum = uint32(-2 * val)
	} else {
		codeNum = uint32(2*val - 1)
	}
	bw.writeUE(codeNum)
}

func (bw *bitWriter) alignZero() {
	for bw.count != 0 {
		bw.writeBit(0)
	}
}

func (bw *bitWriter) writeBytesAligned(b []byte) {
	bw.alignZero()
	bw.buf = append(bw.buf, b...)
}

func (bw *bitWriter) finishRBSP() []byte {
	bw.writeBit(1)
	bw.alignZero()
	return bw.buf
}

func buildNAL(header byte, rbsp []byte) []byte {
	out := make([]byte, 0, len(rbsp)+8)
	out = append(out, header)
	zeros := 0
	for _, b := range rbsp {
		if zeros == 2 && b <= 3 {
			out = append(out, 0x03)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func buildSPS() []byte {
	var bw bitWriter
	bw.writeBits(66, 8)   // profile_idc: Baseline
	bw.writeBits(0xC0, 8) // constraint_set0_flag + constraint_set1_flag
	bw.writeBits(20, 8)   // level_idc: 2.0
	bw.writeUE(0)         // seq_parameter_set_id
	bw.writeUE(0)         // log2_max_frame_num_minus4 (frame_num uses 4 bits)
	bw.writeUE(2)         // pic_order_cnt_type = 2
	bw.writeUE(1)         // max_num_ref_frames
	bw.writeBit(0)        // gaps_in_frame_num_value_allowed_flag
	bw.writeUE(clipMBCols - 1)
	bw.writeUE(clipMBRows - 1)
	bw.writeBit(1) // frame_mbs_only_flag
	bw.writeBit(1) // direct_8x8_inference_flag
	bw.writeBit(0) // frame_cropping_flag
	bw.writeBit(0) // vui_parameters_present_flag
	return buildNAL(0x67, bw.finishRBSP())
}

func buildPPS() []byte {
	var bw bitWriter
	bw.writeUE(0)     // pic_parameter_set_id
	bw.writeUE(0)     // seq_parameter_set_id
	bw.writeBit(0)    // entropy_coding_mode_flag (CAVLC)
	bw.writeBit(0)    // bottom_field_pic_order_in_frame_present_flag
	bw.writeUE(0)     // num_slice_groups_minus1
	bw.writeUE(0)     // num_ref_idx_l0_default_active_minus1
	bw.writeUE(0)     // num_ref_idx_l1_default_active_minus1
	bw.writeBit(0)    // weighted_pred_flag
	bw.writeBits(0, 2) // weighted_bipred_idc
	bw.writeSE(0)     // pic_init_qp_minus26
	bw.writeSE(0)     // pic_init_qs_minus26
	bw.writeSE(0)     // chroma_qp_index_offset
	bw.writeBit(0)    // deblocking_filter_control_present_flag
	bw.writeBit(0)    // constrained_intra_pred_flag
	bw.writeBit(0)    // redundant_pic_cnt_present_flag
	return buildNAL(0x68, bw.finishRBSP())
}

func buildIDRIPCMSlice(yPlane, cbPlane, crPlane []byte) []byte {
	var bw bitWriter
	// Slice header for IDR I-slice
	bw.writeUE(0)     // first_mb_in_slice
	bw.writeUE(7)     // slice_type (all I)
	bw.writeUE(0)     // pic_parameter_set_id
	bw.writeBits(0, 4) // frame_num (log2_max_frame_num = 4)
	bw.writeUE(0)     // idr_pic_id
	bw.writeBit(0)    // no_output_of_prior_pics_flag
	bw.writeBit(0)    // long_term_reference_flag
	bw.writeSE(0)     // slice_qp_delta

	lumaMB := make([]byte, 256)
	cbMB := make([]byte, 64)
	crMB := make([]byte, 64)
	for mbY := 0; mbY < clipMBRows; mbY++ {
		for mbX := 0; mbX < clipMBCols; mbX++ {
			bw.writeUE(25) // mb_type = I_PCM
			for row := 0; row < 16; row++ {
				srcOff := (mbY*16+row)*clipWidth + mbX*16
				copy(lumaMB[row*16:], yPlane[srcOff:srcOff+16])
			}
			for row := 0; row < 8; row++ {
				srcOff := (mbY*8+row)*(clipWidth/2) + mbX*8
				copy(cbMB[row*8:], cbPlane[srcOff:srcOff+8])
				copy(crMB[row*8:], crPlane[srcOff:srcOff+8])
			}
			bw.writeBytesAligned(lumaMB)
			bw.writeBytesAligned(cbMB)
			bw.writeBytesAligned(crMB)
		}
	}
	return buildNAL(0x65, bw.finishRBSP())
}

func buildMoov(sps, pps []byte, sampleSize uint32, chunkOffsets []uint32) []byte {
	duration := uint32(clipFrameCount * clipSampleDelta)
	matrix := []byte{
		0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
	}

	mvhd := fullBox("mvhd", 0, 0,
		u32(0), u32(0),
		u32(clipTimescale), u32(duration),
		u32(0x00010000), u16(0x0100),
		make([]byte, 10),
		matrix,
		make([]byte, 24),
		u32(2), // next_track_ID
	)

	tkhd := fullBox("tkhd", 0, 3,
		u32(0), u32(0),
		u32(1), u32(0), u32(duration),
		make([]byte, 8),
		u16(0), u16(0), u16(0), u16(0),
		matrix,
		u32(clipWidth<<16), u32(clipHeight<<16),
	)

	mdhd := fullBox("mdhd", 0, 0,
		u32(0), u32(0),
		u32(clipTimescale), u32(duration),
		u16(0x55C4), u16(0), // "und"
	)

	hdlr := fullBox("hdlr", 0, 0,
		u32(0),
		[]byte("vide"),
		make([]byte, 12),
		[]byte("VideoHandler\x00"),
	)

	vmhd := fullBox("vmhd", 0, 1, make([]byte, 8))
	urlBox := fullBox("url ", 0, 1)
	dref := fullBox("dref", 0, 0, u32(1), urlBox)
	dinf := box("dinf", dref)

	avcC := box("avcC",
		[]byte{1, sps[1], sps[2], sps[3], 0xFF, 0xE1},
		u16(uint16(len(sps))), sps,
		[]byte{0x01},
		u16(uint16(len(pps))), pps,
	)

	avc1 := box("avc1",
		make([]byte, 6), u16(1),
		make([]byte, 16),
		u16(clipWidth), u16(clipHeight),
		u32(0x00480000), u32(0x00480000),
		u32(0), u16(1),
		make([]byte, 32),
		u16(0x0018), u16(0xFFFF),
		avcC,
	)

	stsd := fullBox("stsd", 0, 0, u32(1), avc1)
	stts := fullBox("stts", 0, 0, u32(1), u32(clipFrameCount), u32(clipSampleDelta))
	stsc := fullBox("stsc", 0, 0, u32(1), u32(1), u32(1), u32(1))
	stsz := fullBox("stsz", 0, 0, u32(sampleSize), u32(clipFrameCount))

	stcoParts := make([][]byte, 0, 1+len(chunkOffsets))
	stcoParts = append(stcoParts, u32(uint32(len(chunkOffsets))))
	for _, off := range chunkOffsets {
		stcoParts = append(stcoParts, u32(off))
	}
	stco := fullBox("stco", 0, 0, stcoParts...)

	stssParts := make([][]byte, 0, 1+clipFrameCount)
	stssParts = append(stssParts, u32(clipFrameCount))
	for i := uint32(1); i <= clipFrameCount; i++ {
		stssParts = append(stssParts, u32(i))
	}
	stss := fullBox("stss", 0, 0, stssParts...)

	stbl := box("stbl", stsd, stts, stsc, stsz, stco, stss)
	minf := box("minf", vmhd, dinf, stbl)
	mdia := box("mdia", mdhd, hdlr, minf)
	trak := box("trak", tkhd, mdia)
	return box("moov", mvhd, trak)
}

func box(typ string, parts ...[]byte) []byte {
	size := uint32(8)
	for _, p := range parts {
		size += uint32(len(p))
	}
	out := make([]byte, 0, size)
	out = append(out, u32(size)...)
	out = append(out, typ...)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func fullBox(typ string, version byte, flags uint32, parts ...[]byte) []byte {
	hdr := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	all := make([][]byte, 0, 1+len(parts))
	all = append(all, hdr)
	all = append(all, parts...)
	return box(typ, all...)
}

func u32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

func u16(v uint16) []byte {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return b[:]
}
