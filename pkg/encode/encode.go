package encode

import (
	"bytes"
	"fmt"

	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/hi265/internal/transform"
	"github.com/Eyevinn/mp4ff/hevc"
)

// EncodeParams holds parameters for HEVC encoding.
type EncodeParams struct {
	Width  int // must be a multiple of 8
	Height int // must be a multiple of 8
	// QPMinus26 is the QP minus 26, as init_qp_minus26 codes it in the PPS, so
	// the zero value is QP 26. For the 8-bit video the generators write, −26..25
	// is QP 0..51; anything outside the QP range of the bit depth is refused.
	QPMinus26 int
	Use8x8CU  bool // code each 16x16 CTU as four 8x8 CUs
	// TileCols and TileRows cut the picture into a uniform tile grid, each tile
	// coded as its own independent slice segment with no filtering across the
	// boundaries. Zero or one of each means no tiles.
	TileCols int
	TileRows int
	// WPP sets entropy_coding_sync_enabled_flag: the picture stays one slice
	// segment, but every CTB row becomes its own CABAC substream, reached through
	// an entry point offset, so a decoder can run the rows as a wavefront. It
	// cannot be combined with tiles — no HEVC profile permits that.
	WPP        bool
	ColorSpace yuv.ColorSpace // default BT601
	Range      yuv.Range      // default LimitedRange
}

// tileCols and tileRows normalise the tile grid: unset means one.
func (p EncodeParams) tileCols() int {
	if p.TileCols < 1 {
		return 1
	}
	return p.TileCols
}

func (p EncodeParams) tileRows() int {
	if p.TileRows < 1 {
		return 1
	}
	return p.TileRows
}

// segments returns the slice segments this picture is emitted as: one per tile,
// or a single one cut into a substream per CTB row when WPP is set.
func (p EncodeParams) segments() ([]segment, error) {
	lay := chooseCodingLayout(p.Width, p.Height, p.Use8x8CU)
	return segmentsForGrid(p.Width, p.Height, lay.ctuSize, p.tileCols(), p.tileRows(), p.WPP)
}

// validateParallelism rejects the one combination of the two parallelism tools
// that no HEVC profile permits, and a tile grid with more columns or rows than
// the picture has CTBs, which spec 7.4.3.3.1 does not allow. It is checked where
// the parameter sets are written as well as where the slice data is, so a PPS
// can never end up announcing something the slices do not carry.
func (p EncodeParams) validateParallelism() error {
	if p.WPP && (p.tileCols() > 1 || p.tileRows() > 1) {
		return fmt.Errorf("tiles combined with wavefront parallel processing is not supported")
	}
	ctbsX := (p.Width + ctuSizeLuma - 1) / ctuSizeLuma
	ctbsY := (p.Height + ctuSizeLuma - 1) / ctuSizeLuma
	if p.tileCols() > ctbsX || p.tileRows() > ctbsY {
		return fmt.Errorf("%dx%d tiles over %dx%d CTBs: there can be at most one tile per CTB in each direction",
			p.tileCols(), p.tileRows(), ctbsX, ctbsY)
	}
	return nil
}

// encoderBitDepth is the bit depth of everything the generators write, luma
// and chroma alike.
const encoderBitDepth = 8

// validateQP refuses a QP no PPS can carry: init_qp_minus26 is bounded to
// −(26 + QpBdOffsetY)..25 (spec 7.4.3.3.1), so the QP to −QpBdOffsetY..51, which
// is 0..51 at 8 bits. A QP outside that made a PPS FFmpeg refuses, and one below
// zero also panicked the forward quantizer. QPMinus26 is compared rather than the
// QP, so that adding 26 cannot overflow.
func (p EncodeParams) validateQP() error {
	lo, hi := transform.LumaQPRange(encoderBitDepth)
	if p.QPMinus26 < lo-26 || p.QPMinus26 > hi-26 {
		return fmt.Errorf("QPMinus26 %d is outside %d..%d, which is QP %d..%d for %d-bit video",
			p.QPMinus26, lo-26, hi-26, lo, hi, encoderBitDepth)
	}
	return nil
}

func (p EncodeParams) qp() int {
	return 26 + p.QPMinus26
}

// validateParamSets refuses what no valid parameter set can carry: a frame size
// that is not a whole number of minimum coding blocks, a QP outside 0..51, a tile
// grid the picture cannot hold, or tiles combined with WPP.
func (p EncodeParams) validateParamSets() error {
	if err := validateFrameDimensions(p.Width, p.Height); err != nil {
		return err
	}
	if err := p.validateQP(); err != nil {
		return err
	}
	return p.validateParallelism()
}

// GenerateVPSSPSPPS returns Annex-B bytes containing VPS + SPS + PPS NALUs.
func GenerateVPSSPSPPS(p EncodeParams) ([]byte, error) {
	if err := p.validateParamSets(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	WriteNALU(&buf, naluVPS, generateVPS())
	WriteNALU(&buf, naluSPS, generateSPS(p.Width, p.Height, p.ColorSpace, p.Range, p.Use8x8CU))
	WriteNALU(&buf, naluPPS, generatePPS(p.qp(), p.tileCols(), p.tileRows(), p.WPP, -1))
	return buf.Bytes(), nil
}

// gridSource builds the source samples of a width x height picture from a grid,
// one flat colour per 16x16 CTU, through planeSource.
func gridSource(grid *yuv.Grid, colors yuv.ColorMap, width, height int) (y, cb, cr []uint8, err error) {
	pg, err := yuv.GridToPlaneGrid(grid, colors)
	if err != nil {
		return nil, nil, nil, err
	}
	return planeSource(pg, width, height)
}

// planeSource builds the source samples of a width x height picture from a
// PlaneGrid, one value per 16x16 or 8x8 block, packed at the picture's own width —
// which is the stride the slice writers index the planes at.
//
// The repacking is the point. yuv.BuildFrameFromPlaneGrid lays the blocks out in a
// frame of whole 16x16 blocks, so a picture whose width is not a multiple of 16 is
// narrower than the buffer holding it: its rightmost CTU is only partly inside the
// picture. Handing those planes to a writer that indexes them as src[y*width+x]
// shears the picture sideways by the remainder on every row, and the encoder then
// faithfully codes the sheared version. Measured with hi265gen -smpte at 120x80
// before this existed: 14050 of 14400 samples differed from the generator's own
// raw output, at a maximum delta of 177.
//
// The crop is YUV420Bytes', which is exactly what the raw output paths write, so a
// .265 and a .yuv built from one grid describe the same picture.
//
// What the grid covers is counted in blocks rather than taken from that frame. An
// odd number of 8x8 blocks does not fill its last 16x16 one, and the strip left
// over is zero samples, not picture.
func planeSource(pg *yuv.PlaneGrid, width, height int) (y, cb, cr []uint8, err error) {
	if pg.BlockSize != 8 && pg.BlockSize != 16 {
		return nil, nil, nil, fmt.Errorf("plane grid block size %d is not supported, want 8 or 16", pg.BlockSize)
	}
	if w, h := pg.Width*pg.BlockSize, pg.Height*pg.BlockSize; w < width || h < height {
		return nil, nil, nil, fmt.Errorf(
			"plane grid covers %dx%d samples, too small for a %dx%d picture",
			w, h, width, height)
	}
	f := yuv.BuildFrameFromPlaneGrid(pg)
	// Width and Height become the visible picture while the planes keep the
	// frame's stride, which is the distinction YUV420Bytes crops on.
	f.Width, f.Height = width, height

	buf := f.YUV420Bytes()
	lumaSize := width * height
	chromaSize := (width / 2) * (height / 2)
	return buf[:lumaSize],
		buf[lumaSize : lumaSize+chromaSize],
		buf[lumaSize+chromaSize : lumaSize+2*chromaSize],
		nil
}

// GenerateIDR returns Annex-B bytes containing an IDR slice NALU.
// The grid and colors define the per-CTU content (each grid cell is one 16x16 CTU).
func GenerateIDR(p EncodeParams, grid *yuv.Grid, colors yuv.ColorMap) ([]byte, error) {
	pg, err := yuv.GridToPlaneGrid(grid, colors)
	if err != nil {
		return nil, err
	}
	return GenerateIDRFromPlane(p, pg)
}

// GenerateIDRFromPlane returns Annex-B bytes containing an IDR slice NALU, with the
// content taken from a PlaneGrid instead of a Grid and ColorMap. A grid cell is a
// whole 16x16 CTU, so the four 8x8 CUs of a Use8x8CU picture all code the same
// colour; a PlaneGrid with BlockSize 8 gives each of them its own. BlockSize 16 is
// exactly GenerateIDR, which is built on it.
func GenerateIDRFromPlane(p EncodeParams, plane *yuv.PlaneGrid) ([]byte, error) {
	if err := validateFrameDimensions(p.Width, p.Height); err != nil {
		return nil, err
	}
	if err := p.validateQP(); err != nil {
		return nil, err
	}
	y, cb, cr, err := planeSource(plane, p.Width, p.Height)
	if err != nil {
		return nil, err
	}

	segs, err := p.segments()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, sg := range segs {
		WriteNALU(&buf, naluIDRWRadl,
			encodeIDRSlice(sg, p.Width, p.Height, p.qp(), p.Use8x8CU, y, cb, cr))
	}
	return buf.Bytes(), nil
}

// GeneratePSkip returns Annex-B bytes containing a P-skip slice NALU.
// All CUs copy from the reference frame with zero motion.
func GeneratePSkip(p EncodeParams, poc int) ([]byte, error) {
	if err := validateFrameDimensions(p.Width, p.Height); err != nil {
		return nil, err
	}
	if err := p.validateQP(); err != nil {
		return nil, err
	}
	segs, err := p.segments()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, sg := range segs {
		WriteNALU(&buf, naluTrailR, encodePSkipSlice(sg, p.Width, p.Height, p.qp(), poc, p.Use8x8CU))
	}
	return buf.Bytes(), nil
}

// EncodeIDRSliceFromSPSPPS encodes an IDR I-slice compatible with external SPS/PPS.
// The grid and colors define the per-CTU content (each grid cell is one 16x16 CTU).
// Returns Annex-B framed IDR_W_RADL NALU.
func EncodeIDRSliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, grid *yuv.Grid, colors yuv.ColorMap) ([]byte, error) {
	if err := validateSPSPPSForIDR(sps, pps); err != nil {
		return nil, err
	}

	w := int(sps.PicWidthInLumaSamples)
	h := int(sps.PicHeightInLumaSamples)
	y, cb, cr, err := gridSource(grid, colors, w, h)
	if err != nil {
		return nil, err
	}

	segs, err := tileSegments(sps, pps)
	if err != nil {
		return nil, err
	}
	sp := idrSliceParamsFromSPSPPS(sps, pps)

	// A tiled picture is one independent slice segment per tile. Each is coded
	// as if the rest of the picture were not there, which is what makes the tile
	// boundaries real: nothing outside a tile is available to predict from.
	var buf bytes.Buffer
	for _, sg := range segs {
		sp.seg = sg
		WriteNALU(&buf, naluIDRWRadl, encodeIDRSliceWithParams(sp, y, cb, cr))
	}
	return buf.Bytes(), nil
}

// EncodeCRASliceFromSPSPPS encodes a CRA (Clean Random Access) I-slice compatible
// with external SPS/PPS at the given picture order count.
// The grid and colors define the per-CTU content (each grid cell is one 16x16 CTU).
//
// Unlike an IDR, a CRA does not reset the picture order count: its POC MSBs are
// derived from the preceding pictures, so a CRA carrying the right
// slice_pic_order_cnt_lsb can be spliced into a running stream as a refresh point
// without breaking POC continuity of what follows (Gradual Decoder Refresh).
//
// Returns Annex-B framed CRA_NUT NALU.
func EncodeCRASliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, grid *yuv.Grid, colors yuv.ColorMap,
	poc int) ([]byte, error) {

	if err := validateSPSPPSForIDR(sps, pps); err != nil {
		return nil, err
	}

	w := int(sps.PicWidthInLumaSamples)
	h := int(sps.PicHeightInLumaSamples)
	y, cb, cr, err := gridSource(grid, colors, w, h)
	if err != nil {
		return nil, err
	}

	segs, err := tileSegments(sps, pps)
	if err != nil {
		return nil, err
	}
	sp := idrSliceParamsFromSPSPPS(sps, pps)
	rps := craRefPicSetParams(sps, poc)
	sp.refPicSet = &rps

	var buf bytes.Buffer
	for _, sg := range segs {
		sp.seg = sg
		WriteNALU(&buf, naluCRA, encodeIDRSliceWithParams(sp, y, cb, cr))
	}
	return buf.Bytes(), nil
}

// EncodePSkipSliceFromSPSPPS encodes a P-skip slice compatible with external SPS/PPS.
// Returns Annex-B framed TRAIL_R NALU.
func EncodePSkipSliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, poc int) ([]byte, error) {
	if err := validateSPSPPS(sps, pps); err != nil {
		return nil, err
	}

	segs, err := tileSegments(sps, pps)
	if err != nil {
		return nil, err
	}
	p := pSkipSliceParamsFromSPSPPS(sps, pps, poc)

	var buf bytes.Buffer
	for _, sg := range segs {
		p.seg = sg
		WriteNALU(&buf, naluTrailR, encodePSkipSliceWithParams(p))
	}
	return buf.Bytes(), nil
}

func validateSPSPPS(sps *hevc.SPS, pps *hevc.PPS) error {
	// Every slice is written with slice_qp_delta 0, so the PPS's initial QP is the
	// slice QP, and the residual writers quantize at it. The chroma offsets of the
	// PPS are applied as well.
	if err := transform.CheckInitQP(int(pps.InitQpMinus26), 8+int(sps.BitDepthLumaMinus8)); err != nil {
		return err
	}
	if err := transform.CheckChromaQPOffsets(transform.ChromaQPOffsets{
		Cb: int(pps.CbQpOffset), Cr: int(pps.CrQpOffset)}, transform.ChromaQPOffsets{}); err != nil {
		return err
	}
	// Tiles are supported, emitted as one independent slice segment per tile, and
	// so is wavefront parallel processing, as one substream per CTB row of a
	// single segment. The two together are not: no HEVC profile permits the
	// combination, and the decoder refuses it as well.
	if pps.EntropyCodingSyncEnabledFlag && pps.TilesEnabledFlag {
		return fmt.Errorf("tiles combined with wavefront parallel processing is not supported")
	}
	// pps_cb_qp_offset and pps_cr_qp_offset are honoured, but a per-CU offset also
	// needs cu_chroma_qp_offset_flag and cu_chroma_qp_offset_idx written into the
	// transform unit (spec 7.3.8.10), which nothing here does.
	if ext := pps.RangeExtension; ext != nil && ext.ChromaQpOffsetListEnabledFlag {
		return fmt.Errorf("chroma_qp_offset_list_enabled_flag is not supported")
	}
	// cu_transquant_bypass_flag precedes cu_skip_flag in every coding unit (spec
	// 7.3.8.5), so a stream that enables it needs the bin written even where
	// nothing is bypassed. Leaving it out desynchronises the decoder at the first
	// CU.
	if pps.TransquantBypassEnabledFlag {
		return fmt.Errorf("transquant_bypass_enabled_flag is not supported")
	}
	return nil
}

// validateIntraSPSPPS adds the checks that only apply where coefficients and
// intra coding units are written, which is every writer except P-skip.
func validateIntraSPSPPS(sps *hevc.SPS, _ *hevc.PPS) error {
	// pcm_flag sits in the intra coding unit whenever pcm_enabled_flag is set and
	// the block size is in the PCM range (spec 7.3.8.5).
	if sps.PCMEnabledFlag {
		return fmt.Errorf("pcm_enabled_flag is not supported")
	}
	return nil
}

func validateSPSPPSForIDR(sps *hevc.SPS, pps *hevc.PPS) error {
	if err := validateSPSPPS(sps, pps); err != nil {
		return err
	}
	if err := validateIntraSPSPPS(sps, pps); err != nil {
		return err
	}
	// Unlike the gray writer, this one codes real samples, and it does so in
	// 8-bit 4:2:0.
	if d := 8 + int(sps.BitDepthLumaMinus8); d != 8 {
		return fmt.Errorf("IDR encoding only supports 8-bit, got %d", d)
	}
	if d := 8 + int(sps.BitDepthChromaMinus8); d != 8 {
		return fmt.Errorf("IDR encoding only supports 8-bit chroma, got %d", d)
	}
	if sps.ChromaFormatIDC != 1 {
		return fmt.Errorf("IDR encoding only supports chroma_format_idc 1 (4:2:0), got %d",
			sps.ChromaFormatIDC)
	}
	// The quantizer here is flat, so a stream with scaling lists would be
	// dequantized with weights this encoder never applied.
	if sps.ScalingListEnabledFlag {
		return fmt.Errorf("scaling_list_enabled_flag is not supported when coding residuals")
	}
	// These change how residual_coding is parsed or reconstructed.
	if ext := sps.RangeExtension; ext != nil {
		switch {
		case ext.PersistentRiceAdaptationEnabledFlag:
			return fmt.Errorf("persistent_rice_adaptation_enabled_flag is not supported")
		case ext.CabacBypassAlignmentEnabledFlag:
			return fmt.Errorf("cabac_bypass_alignment_enabled_flag is not supported")
		case ext.ImplicitRdpcmEnabledFlag:
			return fmt.Errorf("implicit_rdpcm_enabled_flag is not supported")
		case ext.ExtendedPrecisionProcessingFlag:
			return fmt.Errorf("extended_precision_processing_flag is not supported")
		}
	}
	// IDR encoding only supports CTU size 16, with 16x16 CUs (minCb=16) or
	// four 8x8 CUs per CTU (minCb=8)
	log2MinCbSize := int(sps.Log2MinLumaCodingBlockSizeMinus3) + 3
	ctuLog2 := log2MinCbSize + int(sps.Log2DiffMaxMinLumaCodingBlockSize)
	ctuSize := 1 << ctuLog2
	if ctuSize != 16 {
		return fmt.Errorf("IDR encoding only supports CTU size 16, got %d", ctuSize)
	}
	minCbSize := 1 << log2MinCbSize
	if minCbSize != 8 && minCbSize != 16 {
		return fmt.Errorf("IDR encoding only supports min CB size 8 or 16, got %d", minCbSize)
	}
	return nil
}

// chromaArrayType is ChromaArrayType (spec 7.4.3.2.1): chroma_format_idc, or 0
// when the three colour planes are coded separately.
func chromaArrayType(sps *hevc.SPS) int {
	if sps.SeparateColourPlaneFlag {
		return 0
	}
	return int(sps.ChromaFormatIDC)
}

func pSkipSliceParamsFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, poc int) pSkipSliceParams {
	qp := 26 + int(pps.InitQpMinus26) // slice_qp_delta = 0
	return pSkipSliceParams{
		width:                             int(sps.PicWidthInLumaSamples),
		height:                            int(sps.PicHeightInLumaSamples),
		qp:                                qp,
		poc:                               poc,
		ppsID:                             pps.PicParameterSetID,
		numExtraSliceHeaderBits:           pps.NumExtraSliceHeaderBits,
		outputFlagPresent:                 pps.OutputFlagPresentFlag,
		log2MaxPicOrderCntLsb:             int(sps.Log2MaxPicOrderCntLsbMinus4) + 4,
		numShortTermRefPicSets:            int(sps.NumShortTermRefPicSets),
		numLongTermRefPics:                int(sps.NumLongTermRefPics),
		longTermRefPicsPresent:            sps.LongTermRefPicsPresentFlag,
		spsTemporalMvpEnabled:             sps.SpsTemporalMvpEnabledFlag,
		saoEnabled:                        sps.SampleAdaptiveOffsetEnabledFlag,
		cabacInitPresent:                  pps.CabacInitPresentFlag,
		weightedPred:                      pps.WeightedPredFlag,
		numRefIdxL0Active:                 int(pps.NumRefIdxL0DefaultActiveMinus1) + 1,
		chromaArrayType:                   chromaArrayType(sps),
		sliceChromaQpOffsetsPresent:       pps.SliceChromaQpOffsetsPresentFlag,
		deblockingFilterControlPresent:    pps.DeblockingFilterControlPresentFlag,
		deblockingFilterOverrideEnabled:   pps.DeblockingFilterOverrideEnabledFlag,
		deblockingFilterDisabled:          pps.DeblockingFilterDisabledFlag,
		loopFilterAcrossSlicesEnabled:     pps.LoopFilterAcrossSlicesEnabledFlag,
		log2MinCodingBlockSizeMinus3:      int(sps.Log2MinLumaCodingBlockSizeMinus3),
		log2DiffMaxMinLumaCodingBlockSize: int(sps.Log2DiffMaxMinLumaCodingBlockSize),
	}
}

// FrameEncoder provides grid-based HEVC encoding using hi264's yuv package.
type FrameEncoder struct {
	Grid       *yuv.Grid
	Colors     yuv.ColorMap
	QPMinus26  int            // QP minus 26 (0 = QP 26), bounded as EncodeParams.QPMinus26 is
	Use8x8CU   bool           // code each 16x16 CTU as four 8x8 CUs
	TileCols   int            // uniform tile columns (0 or 1 = no tiles)
	TileRows   int            // uniform tile rows (0 or 1 = no tiles)
	WPP        bool           // one CABAC substream per CTB row (excludes tiles)
	Width      int            // pixel width (0 = Grid.Width*16)
	Height     int            // pixel height (0 = Grid.Height*16)
	ColorSpace yuv.ColorSpace // default BT601
	Range      yuv.Range      // default LimitedRange
}

// Encode produces a complete Annex-B IDR frame: VPS + SPS + PPS + IDR slice.
func (e *FrameEncoder) Encode() ([]byte, error) {
	p := e.encodeParams()
	vpsSPSPPS, err := GenerateVPSSPSPPS(p)
	if err != nil {
		return nil, err
	}
	idr, err := GenerateIDR(p, e.Grid, e.Colors)
	if err != nil {
		return nil, err
	}
	return append(vpsSPSPPS, idr...), nil
}

// EncodeVPSSPSPPS writes the VPS, SPS, and PPS NALUs to buf. It refuses what
// GenerateVPSSPSPPS refuses, and then writes nothing.
func (e *FrameEncoder) EncodeVPSSPSPPS(buf *bytes.Buffer) error {
	b, err := GenerateVPSSPSPPS(e.encodeParams())
	if err != nil {
		return err
	}
	buf.Write(b)
	return nil
}

// EncodeIDRSlice produces an Annex-B IDR slice (no VPS/SPS/PPS).
func (e *FrameEncoder) EncodeIDRSlice() ([]byte, error) {
	return GenerateIDR(e.encodeParams(), e.Grid, e.Colors)
}

// EncodePSkipSlice produces an Annex-B P-skip slice.
func (e *FrameEncoder) EncodePSkipSlice(poc int) ([]byte, error) {
	return GeneratePSkip(e.encodeParams(), poc)
}

// EncodeIDRSliceFromSPSPPS produces an Annex-B IDR slice compatible with external SPS/PPS.
func (e *FrameEncoder) EncodeIDRSliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS) ([]byte, error) {
	return EncodeIDRSliceFromSPSPPS(sps, pps, e.Grid, e.Colors)
}

// EncodeCRASliceFromSPSPPS produces an Annex-B CRA slice compatible with external
// SPS/PPS at the given picture order count.
func (e *FrameEncoder) EncodeCRASliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, poc int) ([]byte, error) {
	return EncodeCRASliceFromSPSPPS(sps, pps, e.Grid, e.Colors, poc)
}

// EncodePSkipSliceFromSPSPPS produces an Annex-B P-skip slice compatible with external SPS/PPS.
func (e *FrameEncoder) EncodePSkipSliceFromSPSPPS(sps *hevc.SPS, pps *hevc.PPS, poc int) ([]byte, error) {
	return EncodePSkipSliceFromSPSPPS(sps, pps, poc)
}

// VPSNALUs returns the raw VPS NALU (with 2-byte header, no start code) for MP4.
func (e *FrameEncoder) VPSNALUs() [][]byte {
	return [][]byte{buildNALU(naluVPS, generateVPS())}
}

// SPSNALUs returns the raw SPS NALU (with 2-byte header, no start code) for MP4.
// It refuses a frame size GenerateVPSSPSPPS refuses.
func (e *FrameEncoder) SPSNALUs() ([][]byte, error) {
	p := e.encodeParams()
	if err := validateFrameDimensions(p.Width, p.Height); err != nil {
		return nil, err
	}
	return [][]byte{buildNALU(naluSPS,
		generateSPS(p.Width, p.Height, p.ColorSpace, p.Range, p.Use8x8CU))}, nil
}

// PPSNALUs returns the raw PPS NALU (with 2-byte header, no start code) for MP4.
// It refuses what GenerateVPSSPSPPS refuses: the tile grid it carries depends on
// the frame size as well as on the QP, tiles and WPP.
func (e *FrameEncoder) PPSNALUs() ([][]byte, error) {
	p := e.encodeParams()
	if err := p.validateParamSets(); err != nil {
		return nil, err
	}
	return [][]byte{buildNALU(naluPPS, generatePPS(p.qp(), p.tileCols(), p.tileRows(), p.WPP, -1))}, nil
}

func (e *FrameEncoder) encodeParams() EncodeParams {
	return EncodeParams{
		Width:      e.frameWidth(),
		Height:     e.frameHeight(),
		QPMinus26:  e.QPMinus26,
		Use8x8CU:   e.Use8x8CU,
		TileCols:   e.TileCols,
		TileRows:   e.TileRows,
		WPP:        e.WPP,
		ColorSpace: e.ColorSpace,
		Range:      e.Range,
	}
}

func (e *FrameEncoder) frameWidth() int {
	if e.Width > 0 {
		return e.Width
	}
	if e.Grid != nil {
		return e.Grid.Width * 16
	}
	return 16
}

func (e *FrameEncoder) frameHeight() int {
	if e.Height > 0 {
		return e.Height
	}
	if e.Grid != nil {
		return e.Grid.Height * 16
	}
	return 16
}
