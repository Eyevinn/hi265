// Command hi265gen generates HEVC/H.265 bitstreams or raw images from grid patterns.
//
// Each character in a grid maps to one 16x16 CTU filled with a single flat color.
// For HEVC output (.265, .hevc, .mp4), CTUs are encoded as intra with DC prediction.
// For raw output (.png, .jpg, .yuv, .y4m), the grid pattern is rendered directly.
//
// In grid-only mode (-gi or -gp/-gc, no -w/-h), the frame size equals the grid
// size in CTUs. With -w/-h, the pattern tiles to fill custom dimensions,
// and -text adds a text overlay using format patterns.
//
// Usage:
//
//	hi265gen -gi pattern.gridimg -o output.265
//	hi265gen -gi pattern.gridimg -w 176 -h 80 -n 10 -text "%03d" -o output.265
//	hi265gen -w 176 -h 80 -n 10 -text "%03d" -o output.265
//	hi265gen -smpte -w 320 -h 240 -n 100 -text "%03d" -f 265 -o - | ffplay -i -
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/hi265/internal"
	"github.com/Eyevinn/hi265/internal/transform"
	"github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/hi265/pkg/timecode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"
)

const appName = "hi265gen"

var usg = `%s - generate HEVC/H.265 bitstreams or raw images from grid patterns.

Usage:

  %s -gi pattern.gridimg -o output.265
  %s -gi pattern.gridimg -w 176 -h 80 -n 10 -text "%%03d" -o output.265
  %s -w 176 -h 80 -n 10 -text "%%03d" -o output.265
  %s -smpte -w 320 -h 240 -n 100 -text "%%03d" -f 265 -o - | ffplay -i -

Output format is detected from the file extension, or set explicitly with -f:
  265/hevc   H.265 Annex-B bitstream (VPS+SPS+PPS once, then N slices)
  mp4        Fragmented MP4 (CMAF-compatible, configurable fps and fragment duration)
  y4m        Y4M multi-frame file
  yuv        Raw YUV420 (auto-adds _WxH_yuv420p suffix)
  png        PNG image (numbered _NNNN if -n > 1)
  jpg/jpeg   JPEG image (numbered _NNNN if -n > 1, -q for quality)
  %%          Numbered images (e.g. frame_%%03d.png or frame_%%03d.jpg)

Use -o - to write to stdout (requires -f to set the format).

Time Code SEI (-timecode) embeds the same HH:MM:SS:FF timecode as SEI NAL units
(payload type 136, in a PREFIX_SEI NALU per picture) for 265/mp4 output; read it
back with ffprobe's per-frame timecode tag. -start-frame N offsets the timecode,
the text counters, and (mp4) the media timeline and fragment sequence numbers so
independently generated segments concatenate continuously. -fps accepts 25,
30000/1001 or 29.97/59.94/23.976; fractional rates set the MP4 media timescale
to the numerator and the sample duration to the denominator, while timecodes
count at the nominal integer rate. -drop-frame selects NTSC drop-frame counting
(only valid at 29.97 or 59.94).

Options:
`

type colorFlags []string

func (c *colorFlags) String() string { return strings.Join(*c, ", ") }
func (c *colorFlags) Set(s string) error {
	*c = append(*c, s)
	return nil
}

type options struct {
	version   bool
	grid      string
	colors    colorFlags
	imgFile   string
	format    string
	rgb       bool
	smpte     bool
	width     int
	height    int
	numFrames int
	text      string
	textScale int
	textBg    string
	fg        string
	bg        string
	qp        int
	use8x8    bool
	tiles     string
	// tileCols and tileRows are parsed from tiles.
	tileCols    int
	tileRows    int
	wpp         bool
	idrInterval int
	bpp         int
	kbps        int
	jpegQual    int
	fpsStr      string // raw -fps value (N, NUM/DEN, or NTSC decimal)
	fps         int    // integer timecode counting rate = round(fpsNum/fpsDen)
	fpsNum      int    // exact frame-rate numerator (MP4 media timescale)
	fpsDen      int    // exact frame-rate denominator (MP4 sample duration)
	dropFrame   bool
	fragDur     int
	colorspace  string
	fullRange   bool
	timecode    bool
	startFrame  int
	output      string
}

func parseOptions(fs *flag.FlagSet, args []string) (*options, error) {
	var opts options
	fs.BoolVar(&opts.version, "version", false, "Get hi265 version")
	fs.StringVar(&opts.grid, "gp", "", "grid pattern (rows separated by commas)")
	fs.Var(&opts.colors, "gc", "color spec: char=Y,Cb,Cr (or R,G,B with -rgb) (repeatable)")
	fs.StringVar(&opts.imgFile, "gi", "", "grid image file (.gridimg, alternative to -gp/-gc)")
	fs.StringVar(&opts.format, "f", "", "output format (265, hevc, mp4, y4m, yuv, png, jpg); required with -o -")
	fs.BoolVar(&opts.rgb, "rgb", false, "interpret -gc color values as RGB instead of YCbCr")
	fs.BoolVar(&opts.smpte, "smpte", false, "use 75% SMPTE color bars as pattern")
	fs.IntVar(&opts.width, "w", 0, "frame width in pixels (must be even; default: grid-derived)")
	fs.IntVar(&opts.height, "h", 0, "frame height in pixels (must be even; default: grid-derived)")
	fs.IntVar(&opts.numFrames, "n", 1, "number of frames")
	fs.StringVar(&opts.text, "text", "", "text overlay pattern (e.g. \"%03d\", \"%mm:%ss.%ff\")")
	fs.IntVar(&opts.textScale, "text-scale", 0, "text scale factor (0 = auto)")
	fs.StringVar(&opts.textBg, "text-bg", "", "text background box color (R,G,B)")
	fs.StringVar(&opts.fg, "fg", "255,255,255", "foreground RGB color for text (R,G,B)")
	fs.StringVar(&opts.bg, "bg", "0,0,0", "background RGB color for text (R,G,B)")
	fs.IntVar(&opts.qp, "qp", 26, "quantization parameter (0-51)")
	fs.StringVar(&opts.tiles, "tiles", "",
		"cut each picture into a uniform CxR tile grid (e.g. 2x2). Each tile is an "+
			"independent slice segment and no loop filter crosses a tile boundary")
	fs.BoolVar(&opts.wpp, "wpp", false,
		"wavefront parallel processing: code each CTU row as its own CABAC substream, "+
			"so a decoder can run the rows in parallel (cannot be combined with -tiles)")
	fs.BoolVar(&opts.use8x8, "8x8", false,
		"code each 16x16 CTU as four independent 8x8 CUs (finer coding granularity)")
	fs.IntVar(&opts.idrInterval, "idr-interval", 0, "frames between IDR frames (0 = every frame is IDR)")
	fs.IntVar(&opts.bpp, "bpp", 0, "target bytes per picture (pad with filler NALUs)")
	fs.IntVar(&opts.kbps, "kbps", 0, "target bitrate in kbit/s (converted to bytes per picture using -fps)")
	fs.IntVar(&opts.jpegQual, "q", 85, "JPEG quality (1-100)")
	fs.StringVar(&opts.fpsStr, "fps", "25",
		"framerate for MP4 and timestamp specifiers: integer (25), rational (30000/1001), "+
			"or NTSC decimal (29.97/59.94/23.976)")
	fs.IntVar(&opts.fragDur, "frag-dur", 25, "fragment duration in frames for MP4 output")
	fs.StringVar(&opts.colorspace, "colorspace", "bt601", "color space (bt601, bt709, bt2020)")
	fs.BoolVar(&opts.fullRange, "full-range", false, "use full-range YCbCr (0-255)")
	fs.BoolVar(&opts.timecode, "timecode", false,
		"emit a Time Code SEI (payload type 136, timecode HH:MM:SS:FF derived from -fps) "+
			"per picture (265/mp4 only)")
	fs.IntVar(&opts.startFrame, "start-frame", 0,
		"starting frame number: offsets frame counters, timecodes, the Time Code SEI, "+
			"and (mp4) the media timeline, so segments concatenate continuously")
	fs.BoolVar(&opts.dropFrame, "drop-frame", false,
		"use NTSC drop-frame timecode counting (only valid for -fps 29.97 or 59.94)")
	fs.StringVar(&opts.output, "o", "", "output file (required)")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, usg, appName, appName, appName, appName, appName)
		fs.PrintDefaults()
	}
	err := fs.Parse(args[1:])
	return &opts, err
}

func parseRGBWithCS(s string, cs yuv.ColorSpace, rng yuv.Range) (yuv.Color, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		return yuv.Color{}, fmt.Errorf("expected R,G,B got %q", s)
	}
	var rgb [3]uint8
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return yuv.Color{}, fmt.Errorf("invalid color component %q: %w", p, err)
		}
		if v < 0 || v > 255 {
			return yuv.Color{}, fmt.Errorf("color component %d out of range [0,255]", v)
		}
		rgb[i] = uint8(v)
	}
	return yuv.RGBToYCbCrCS(rgb[0], rgb[1], rgb[2], cs, rng), nil
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func openOutput(path string) (io.WriteCloser, error) {
	if path == "-" {
		return nopCloser{os.Stdout}, nil
	}
	return os.Create(path)
}

// parseFPS parses a -fps value into an exact numerator/denominator. It accepts
// an integer ("25"), a rational ("30000/1001"), or the common NTSC decimals
// ("23.976", "29.97", "59.94", "119.88"), which map to their exact 1001
// fractions. Other decimals are rejected in favour of the explicit NUM/DEN form.
func parseFPS(s string) (num, den int, err error) {
	s = strings.TrimSpace(s)
	if numStr, denStr, ok := strings.Cut(s, "/"); ok {
		n, e1 := strconv.Atoi(strings.TrimSpace(numStr))
		d, e2 := strconv.Atoi(strings.TrimSpace(denStr))
		if e1 != nil || e2 != nil {
			return 0, 0, fmt.Errorf("invalid fps %q (expected N or NUM/DEN)", s)
		}
		if d <= 0 {
			return 0, 0, fmt.Errorf("fps denominator must be positive, got %d", d)
		}
		return n, d, nil
	}
	if strings.ContainsRune(s, '.') {
		switch s {
		case "23.976", "23.98":
			return 24000, 1001, nil
		case "29.97":
			return 30000, 1001, nil
		case "59.94":
			return 60000, 1001, nil
		case "119.88":
			return 120000, 1001, nil
		}
		return 0, 0, fmt.Errorf("unsupported fractional fps %q "+
			"(use NUM/DEN, e.g. 30000/1001, or 23.976/29.97/59.94)", s)
	}
	n, e := strconv.Atoi(s)
	if e != nil {
		return 0, 0, fmt.Errorf("invalid fps %q (expected N or NUM/DEN)", s)
	}
	return n, 1, nil
}

// resolveFormat determines the output format from -f flag or file extension.
func resolveFormat(output, format string) (string, error) {
	if format != "" {
		f := strings.ToLower(strings.TrimPrefix(format, "."))
		switch f {
		case "265", "hevc", "mp4", "y4m", "yuv", "png", "jpg", "jpeg":
			return f, nil
		default:
			return "", fmt.Errorf("unknown format %q (use 265, hevc, mp4, y4m, yuv, png, or jpg)", f)
		}
	}
	if output == "-" {
		return "", fmt.Errorf("-f is required when writing to stdout (-o -)")
	}
	if strings.Contains(output, "%") {
		return "pattern", nil
	}
	ext := strings.ToLower(filepath.Ext(output))
	switch ext {
	case ".265", ".hevc":
		return "265", nil
	case ".mp4":
		return "mp4", nil
	case ".y4m":
		return "y4m", nil
	case ".yuv":
		return "yuv", nil
	case ".png":
		return "png", nil
	case ".jpg", ".jpeg":
		return "jpg", nil
	default:
		return "", fmt.Errorf("unknown output format %q"+
			" (use .265, .hevc, .mp4, .y4m, .yuv, .png, .jpg, or %% pattern; or set -f)", ext)
	}
}

func main() {
	if err := run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// parseTileGrid reads a CxR tile grid, where an empty string means no tiles.
func parseTileGrid(spec string) (cols, rows int, err error) {
	if spec == "" {
		return 1, 1, nil
	}
	parts := strings.SplitN(strings.ToLower(spec), "x", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("bad -tiles %q, want CxR such as 2x2", spec)
	}
	if cols, err = strconv.Atoi(parts[0]); err != nil || cols < 1 {
		return 0, 0, fmt.Errorf("bad -tiles column count in %q", spec)
	}
	if rows, err = strconv.Atoi(parts[1]); err != nil || rows < 1 {
		return 0, 0, fmt.Errorf("bad -tiles row count in %q", spec)
	}
	return cols, rows, nil
}

func run(args []string) error {
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	opts, err := parseOptions(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if opts.version {
		fmt.Printf("%s %s\n", appName, internal.Version())
		return nil
	}

	if opts.tileCols, opts.tileRows, err = parseTileGrid(opts.tiles); err != nil {
		return err
	}
	if opts.wpp && (opts.tileCols > 1 || opts.tileRows > 1) {
		return fmt.Errorf("-wpp cannot be combined with -tiles: no HEVC profile permits it")
	}

	// Convert literal \n sequences to newlines in text pattern.
	opts.text = strings.ReplaceAll(opts.text, `\n`, "\n")

	if opts.output == "" {
		fs.Usage()
		return fmt.Errorf("-o output file is required")
	}

	if (opts.grid != "" || len(opts.colors) > 0) && opts.imgFile != "" {
		return fmt.Errorf("-gi and -gp/-gc are mutually exclusive")
	}
	if opts.smpte && (opts.imgFile != "" || opts.grid != "") {
		return fmt.Errorf("-smpte is mutually exclusive with -gi and -gp/-gc")
	}

	cs, err := yuv.ParseColorSpace(opts.colorspace)
	if err != nil {
		return err
	}
	var rng yuv.Range
	if opts.fullRange {
		rng = yuv.FullRange
	}

	var patGrid *yuv.Grid
	var patColors yuv.ColorMap
	isStdout := opts.output == "-"
	hasGridInput := opts.imgFile != "" || opts.grid != "" || opts.smpte

	if opts.smpte {
		// Deferred: SMPTE grid created after mbWidth is known.
	} else if opts.imgFile != "" {
		f, ferr := os.Open(opts.imgFile)
		if ferr != nil {
			return ferr
		}
		defer f.Close()
		var fileCS yuv.ColorSpace
		patGrid, patColors, fileCS, err = yuv.ParseImageFileCS(f, opts.rgb, cs, rng)
		if err != nil {
			return fmt.Errorf("parsing image file: %w", err)
		}
		if opts.colorspace == "bt601" {
			cs = fileCS
		}
	} else if opts.grid != "" {
		patGrid, err = yuv.ParseGrid(opts.grid)
		if err != nil {
			return fmt.Errorf("parsing grid: %w", err)
		}
		patColors = make(yuv.ColorMap)
		for _, cspec := range opts.colors {
			ch, c, cerr := yuv.ParseColorSpecCS(cspec, opts.rgb, cs, rng)
			if cerr != nil {
				return fmt.Errorf("parsing color: %w", cerr)
			}
			patColors[ch] = c
		}
	}

	tiled := opts.width > 0 || opts.height > 0

	if !hasGridInput && !tiled {
		fs.Usage()
		return fmt.Errorf("either grid input (-gi or -gp/-gc) or -w/-h with -text is required")
	}
	if !hasGridInput && tiled && opts.text == "" {
		return fmt.Errorf("-text is required when using -w/-h without grid input (-gi or -gp/-gc)")
	}

	if tiled {
		if opts.width <= 0 || opts.width%2 != 0 {
			return fmt.Errorf("width must be a positive even number, got %d", opts.width)
		}
		if opts.height <= 0 || opts.height%2 != 0 {
			return fmt.Errorf("height must be a positive even number, got %d", opts.height)
		}
	}
	if opts.numFrames <= 0 {
		return fmt.Errorf("number of frames must be positive, got %d", opts.numFrames)
	}
	// -qp is the absolute QP, in the range of the 8-bit video hi265gen writes.
	if lo, hi := transform.LumaQPRange(8); opts.qp < lo || opts.qp > hi {
		return fmt.Errorf("QP must be %d-%d, got %d", lo, hi, opts.qp)
	}
	if opts.idrInterval < 0 {
		return fmt.Errorf("idr-interval must be non-negative, got %d", opts.idrInterval)
	}
	if opts.bpp < 0 {
		return fmt.Errorf("bpp must be non-negative, got %d", opts.bpp)
	}
	if opts.kbps < 0 {
		return fmt.Errorf("kbps must be non-negative, got %d", opts.kbps)
	}
	if opts.bpp > 0 && opts.kbps > 0 {
		return fmt.Errorf("-bpp and -kbps are mutually exclusive")
	}
	num, den, err := parseFPS(opts.fpsStr)
	if err != nil {
		return err
	}
	opts.fpsNum, opts.fpsDen = num, den
	opts.fps = (num + den/2) / den // nominal integer counting rate (29.97 -> 30)
	if opts.fps <= 0 {
		return fmt.Errorf("fps must be positive, got %q", opts.fpsStr)
	}
	if opts.dropFrame {
		isNTSC := opts.fpsDen == 1001 && (opts.fpsNum == 30000 || opts.fpsNum == 60000)
		if !isNTSC {
			return fmt.Errorf("-drop-frame is only valid for -fps 29.97 (30000/1001) or 59.94 (60000/1001)")
		}
	}
	if opts.startFrame < 0 {
		return fmt.Errorf("start-frame must be non-negative, got %d", opts.startFrame)
	}
	if opts.kbps > 0 {
		// bytes per frame = (kbps*1000/8) / fps, using the exact fps = num/den.
		opts.bpp = opts.kbps * 1000 * opts.fpsDen / (8 * opts.fpsNum)
	}
	if opts.fragDur <= 0 {
		return fmt.Errorf("frag-dur must be positive, got %d", opts.fragDur)
	}

	fgColor, err := parseRGBWithCS(opts.fg, cs, rng)
	if err != nil {
		return fmt.Errorf("parsing -fg: %w", err)
	}
	bgColor, err := parseRGBWithCS(opts.bg, cs, rng)
	if err != nil {
		return fmt.Errorf("parsing -bg: %w", err)
	}

	var frameW, frameH int
	if tiled {
		frameW = opts.width
		frameH = opts.height
	} else if opts.smpte {
		frameW = 7 * 16
		frameH = 16
	} else {
		frameW = patGrid.Width * 16
		frameH = patGrid.Height * 16
	}

	mbWidth := (frameW + 15) / 16
	mbHeight := (frameH + 15) / 16

	if opts.smpte {
		patGrid, patColors = yuv.SMPTEBarsGridCS(mbWidth, cs, rng)
	}

	textScale := opts.textScale
	if textScale == 0 && opts.text != "" {
		// Scale for the widest overlay in the sequence (the last frame number
		// has the most digits), so -start-frame and large counters still fit.
		sampleText := timecode.FormatText(opts.text,
			opts.startFrame+opts.numFrames-1, opts.fps, opts.dropFrame)
		textScale = yuv.AutoTextScale(sampleText, mbWidth, mbHeight)
	}

	var textBg *yuv.Color
	if opts.textBg != "" && opts.text != "" {
		c, derr := parseRGBWithCS(opts.textBg, cs, rng)
		if derr != nil {
			return fmt.Errorf("parsing -text-bg: %w", derr)
		}
		textBg = &c
	}

	// Resolve output format
	outFmt, err := resolveFormat(opts.output, opts.format)
	if err != nil {
		return err
	}

	// The Time Code SEI is a bitstream feature: it only exists for the coded
	// output formats.
	if opts.timecode {
		switch outFmt {
		case "265", "hevc", "mp4":
		default:
			return fmt.Errorf("-timecode requires 265/hevc or mp4 output, got %q", outFmt)
		}
	}

	// Validate stdout restrictions
	if isStdout {
		switch outFmt {
		case "yuv":
			return fmt.Errorf("yuv format cannot be used with stdout (adds _WxH suffix to filename)")
		case "pattern":
			return fmt.Errorf("pattern format cannot be used with stdout")
		case "png", "jpg":
			if opts.numFrames > 1 {
				return fmt.Errorf("%s format with -n > 1 cannot be used with stdout", outFmt)
			}
		}
	}

	switch outFmt {
	case "265", "hevc":
		return generateH265(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	case "mp4":
		return generateMP4(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	case "y4m":
		return generateY4M(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	case "yuv":
		return generateYUV(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg)
	case "pattern":
		return generateFormattedImages(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	case "png", "jpg", "jpeg":
		return generateNumberedImages(opts, frameW, frameH, mbWidth, mbHeight,
			bgColor, fgColor, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	default:
		return fmt.Errorf("unknown output format %q", outFmt)
	}
}

// buildFrameGrid creates the grid and color map for frame i.
// In grid-only mode (tiled=false), the pattern is used directly.
// In text mode (tiled=true, text!=""), a text grid is created,
// optionally with a tiled pattern background.
// In tiled mode without text (tiled=true, text==""), the pattern
// tiles to fill the frame.
func buildFrameGrid(i int, patGrid *yuv.Grid, patColors yuv.ColorMap,
	mbW, mbH, scale, rate int, dropFrame bool, text string, bg, fg yuv.Color,
	textBg *yuv.Color, tiled bool) (*yuv.Grid, yuv.ColorMap, error) {

	if !tiled {
		return patGrid, patColors, nil
	}

	if text != "" {
		formatted := timecode.FormatText(text, i, rate, dropFrame)
		grid, colors, err := yuv.TextGrid(formatted, mbW, mbH, scale, bg, fg, textBg)
		if err != nil {
			return nil, nil, err
		}
		if patGrid != nil {
			grid, colors, err = yuv.TileBackground(grid, colors, patGrid, patColors)
			if err != nil {
				return nil, nil, err
			}
		}
		return grid, colors, nil
	}

	// Tiled mode without text: solid bg + tile pattern
	chars := make([][]byte, mbH)
	for y := range mbH {
		chars[y] = make([]byte, mbW)
		for x := range mbW {
			chars[y][x] = '.'
		}
	}
	bgGrid := &yuv.Grid{Chars: chars, Width: mbW, Height: mbH}
	bgColors := yuv.ColorMap{'.': bg}

	grid, colors, err := yuv.TileBackground(bgGrid, bgColors, patGrid, patColors)
	if err != nil {
		return nil, nil, err
	}
	return grid, colors, nil
}

// withTimeCode prepends a Time Code SEI NALU (payload type 136 in a PREFIX_SEI
// NALU, timecode for frameIdx at opts.fps) to an Annex-B slice when -timecode is
// set. The SEI precedes the VCL slice in the access unit and composes with both
// IDR and P_Skip slices. When -timecode is off it returns slice unchanged.
func withTimeCode(opts *options, frameIdx int, slice []byte) ([]byte, error) {
	if !opts.timecode {
		return slice, nil
	}
	h, m, s, fr, dropped := timecode.Components(
		int64(opts.startFrame+frameIdx), opts.fps, opts.dropFrame)
	seiNALU, err := encode.GenerateTimeCodeSEI(encode.TimeCode{
		Hours: uint8(h), Minutes: uint8(m), Seconds: uint8(s), Frames: uint16(fr),
		Dropped: dropped, DropFrame: opts.dropFrame,
	})
	if err != nil {
		return nil, fmt.Errorf("frame %d: time code SEI: %w", frameIdx, err)
	}
	out := make([]byte, 0, len(seiNALU)+len(slice))
	out = append(out, seiNALU...)
	out = append(out, slice...)
	return out, nil
}

func padSlice(slice []byte, bpp int, frameIdx int) ([]byte, error) {
	if bpp <= 0 {
		return slice, nil
	}
	padded, err := encode.PadSlice(slice, bpp)
	if err != nil {
		return nil, fmt.Errorf("frame %d: %w", frameIdx, err)
	}
	return padded, nil
}

func generateH265(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	grid, colors, err := buildFrameGrid(opts.startFrame, patGrid, patColors,
		mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
	if err != nil {
		return err
	}

	enc := &encode.FrameEncoder{
		Grid:       grid,
		Colors:     colors,
		QPMinus26:  opts.qp - 26,
		Use8x8CU:   opts.use8x8,
		TileCols:   opts.tileCols,
		TileRows:   opts.tileRows,
		WPP:        opts.wpp,
		Width:      frameW,
		Height:     frameH,
		ColorSpace: cs,
		Range:      rng,
	}

	// The parameter sets are built before the output is created, so a frame size,
	// QP or tile grid they cannot carry leaves no file behind.
	var paramBuf bytes.Buffer
	if err := enc.EncodeVPSSPSPPS(&paramBuf); err != nil {
		return err
	}

	f, err := openOutput(opts.output)
	if err != nil {
		return err
	}
	defer f.Close()

	// Write VPS+SPS+PPS once
	if _, err := f.Write(paramBuf.Bytes()); err != nil {
		return err
	}

	if opts.idrInterval > 0 {
		err = generateH265WithPSkip(f, opts, mbWidth, mbHeight,
			bg, fg, enc, patGrid, patColors, tiled, textScale, textBg)
	} else {
		err = generateH265AllIDR(f, opts, frameW, frameH, mbWidth, mbHeight,
			bg, fg, patGrid, patColors, tiled, textScale, textBg, cs, rng)
	}
	if err != nil {
		return err
	}

	idrInfo := ""
	if opts.idrInterval > 0 {
		idrInfo = fmt.Sprintf(", IDR every %d frames", opts.idrInterval)
	}
	bppInfo := ""
	if opts.bpp > 0 {
		bppInfo = fmt.Sprintf(", bpp=%d", opts.bpp)
	}
	fmt.Fprintf(os.Stderr, "Wrote %d frames %dx%d (HEVC, QP=%d%s%s) to %s\n",
		opts.numFrames, frameW, frameH, opts.qp, idrInfo, bppInfo, opts.output)
	return nil
}

func generateH265AllIDR(f io.Writer, opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	for i := range opts.numFrames {
		grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
			mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
		if err != nil {
			return err
		}
		enc := &encode.FrameEncoder{
			Grid:       grid,
			Colors:     colors,
			QPMinus26:  opts.qp - 26,
			Use8x8CU:   opts.use8x8,
			TileCols:   opts.tileCols,
			TileRows:   opts.tileRows,
			WPP:        opts.wpp,
			Width:      frameW,
			Height:     frameH,
			ColorSpace: cs,
			Range:      rng,
		}
		slice, err := enc.EncodeIDRSlice()
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		if slice, err = withTimeCode(opts, i, slice); err != nil {
			return err
		}
		if slice, err = padSlice(slice, opts.bpp, i); err != nil {
			return err
		}
		if _, err := f.Write(slice); err != nil {
			return err
		}
	}
	return nil
}

func generateH265WithPSkip(f io.Writer, opts *options, mbWidth, mbHeight int,
	bg, fg yuv.Color, enc *encode.FrameEncoder, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color) error {

	poc := 1

	for i := range opts.numFrames {
		if i%opts.idrInterval == 0 {
			grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
				mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
			if err != nil {
				return err
			}
			enc.Grid = grid
			enc.Colors = colors
			slice, err := enc.EncodeIDRSlice()
			if err != nil {
				return fmt.Errorf("frame %d (IDR): %w", i, err)
			}
			if slice, err = withTimeCode(opts, i, slice); err != nil {
				return err
			}
			if slice, err = padSlice(slice, opts.bpp, i); err != nil {
				return err
			}
			if _, err := f.Write(slice); err != nil {
				return err
			}
			poc = 1
		} else {
			slice, err := enc.EncodePSkipSlice(poc)
			if err != nil {
				return fmt.Errorf("frame %d (P_Skip): %w", i, err)
			}
			if slice, err = withTimeCode(opts, i, slice); err != nil {
				return err
			}
			if slice, err = padSlice(slice, opts.bpp, i); err != nil {
				return err
			}
			if _, err := f.Write(slice); err != nil {
				return err
			}
			poc++
		}
	}
	return nil
}

func generateMP4(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	grid, colors, err := buildFrameGrid(opts.startFrame, patGrid, patColors,
		mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
	if err != nil {
		return err
	}

	enc := &encode.FrameEncoder{
		Grid:       grid,
		Colors:     colors,
		QPMinus26:  opts.qp - 26,
		Use8x8CU:   opts.use8x8,
		TileCols:   opts.tileCols,
		TileRows:   opts.tileRows,
		WPP:        opts.wpp,
		Width:      frameW,
		Height:     frameH,
		ColorSpace: cs,
		Range:      rng,
	}

	// As for Annex-B output, the parameter sets are built before the output is
	// created, so a frame size, QP or tile grid they cannot carry leaves no file.
	spsNALUs, err := enc.SPSNALUs()
	if err != nil {
		return err
	}
	ppsNALUs, err := enc.PPSNALUs()
	if err != nil {
		return err
	}

	f, err := openOutput(opts.output)
	if err != nil {
		return err
	}
	defer f.Close()

	// Create init segment with HEVC descriptor
	init := mp4.CreateEmptyInit()
	// The media timescale is the exact frame-rate numerator and each sample
	// lasts fpsDen ticks, so fractional rates (e.g. 30000/1001) are exact.
	init.AddEmptyTrack(uint32(opts.fpsNum), "video", "und")
	trak := init.Moov.Trak
	if err := trak.SetHEVCDescriptor("hvc1", enc.VPSNALUs(), spsNALUs, ppsNALUs, nil, true); err != nil {
		return fmt.Errorf("set HEVC descriptor: %w", err)
	}
	if err := init.Encode(f); err != nil {
		return fmt.Errorf("write init segment: %w", err)
	}

	// Encode all frames
	type frameSample struct {
		data  []byte
		isIDR bool
	}
	samples := make([]frameSample, 0, opts.numFrames)

	if opts.idrInterval > 0 {
		poc := 1
		for i := range opts.numFrames {
			if i%opts.idrInterval == 0 {
				g, c, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
					mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
				if err != nil {
					return err
				}
				enc.Grid = g
				enc.Colors = c
				slice, err := enc.EncodeIDRSlice()
				if err != nil {
					return fmt.Errorf("frame %d (IDR): %w", i, err)
				}
				if slice, err = withTimeCode(opts, i, slice); err != nil {
					return err
				}
				if slice, err = padSlice(slice, opts.bpp, i); err != nil {
					return err
				}
				samples = append(samples, frameSample{data: slice, isIDR: true})
				poc = 1
			} else {
				slice, err := enc.EncodePSkipSlice(poc)
				if err != nil {
					return fmt.Errorf("frame %d (P_Skip): %w", i, err)
				}
				if slice, err = withTimeCode(opts, i, slice); err != nil {
					return err
				}
				if slice, err = padSlice(slice, opts.bpp, i); err != nil {
					return err
				}
				samples = append(samples, frameSample{data: slice, isIDR: false})
				poc++
			}
		}
	} else {
		for i := range opts.numFrames {
			g, c, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
				mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
			if err != nil {
				return err
			}
			enc := &encode.FrameEncoder{
				Grid:       g,
				Colors:     c,
				QPMinus26:  opts.qp - 26,
				Use8x8CU:   opts.use8x8,
				TileCols:   opts.tileCols,
				TileRows:   opts.tileRows,
				WPP:        opts.wpp,
				Width:      frameW,
				Height:     frameH,
				ColorSpace: cs,
				Range:      rng,
			}
			slice, err := enc.EncodeIDRSlice()
			if err != nil {
				return fmt.Errorf("frame %d: %w", i, err)
			}
			if slice, err = withTimeCode(opts, i, slice); err != nil {
				return err
			}
			if slice, err = padSlice(slice, opts.bpp, i); err != nil {
				return err
			}
			samples = append(samples, frameSample{data: slice, isIDR: true})
		}
	}

	// Write samples as fragmented MP4. start-frame offsets the media timeline
	// (sample decode times) and the fragment sequence numbers so independently
	// generated segments concatenate continuously.
	seqNum := uint32(opts.startFrame/opts.fragDur) + 1
	for fragStart := 0; fragStart < len(samples); fragStart += opts.fragDur {
		fragEnd := min(fragStart+opts.fragDur, len(samples))

		frag, err := mp4.CreateFragment(seqNum, 1)
		if err != nil {
			return fmt.Errorf("create fragment %d: %w", seqNum, err)
		}

		for i := fragStart; i < fragEnd; i++ {
			sampleData := avc.ConvertByteStreamToNaluSample(samples[i].data)
			flags := mp4.SyncSampleFlags
			if !samples[i].isIDR {
				flags = mp4.NonSyncSampleFlags
			}
			frag.AddFullSample(mp4.FullSample{
				Sample: mp4.Sample{
					Flags:                 flags,
					Dur:                   uint32(opts.fpsDen),
					Size:                  uint32(len(sampleData)),
					CompositionTimeOffset: 0,
				},
				DecodeTime: uint64(opts.startFrame+i) * uint64(opts.fpsDen),
				Data:       sampleData,
			})
		}

		seg := mp4.NewMediaSegment()
		seg.AddFragment(frag)
		if err := seg.Encode(f); err != nil {
			return fmt.Errorf("write segment %d: %w", seqNum, err)
		}
		seqNum++
	}

	idrInfo := ""
	if opts.idrInterval > 0 {
		idrInfo = fmt.Sprintf(", IDR every %d frames", opts.idrInterval)
	}
	bppInfo := ""
	if opts.bpp > 0 {
		bppInfo = fmt.Sprintf(", bpp=%d", opts.bpp)
	}
	fmt.Fprintf(os.Stderr, "Wrote %d frames %dx%d (HEVC, QP=%d, %s fps, frag=%d%s%s) to %s\n",
		opts.numFrames, frameW, frameH, opts.qp, opts.fpsStr, opts.fragDur, idrInfo, bppInfo, opts.output)
	return nil
}

func generateY4M(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	f, err := openOutput(opts.output)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := yuv.WriteY4MHeaderCS(f, frameW, frameH, cs, rng); err != nil {
		return err
	}

	for i := range opts.numFrames {
		grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
			mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
		if err != nil {
			return err
		}
		frame, err := yuv.BuildFrame(grid, colors)
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		frame.Width = frameW
		frame.Height = frameH
		if err := yuv.WriteY4MFrame(f, frame); err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
	}

	fmt.Fprintf(os.Stderr, "Wrote %d frames %dx%d to %s\n",
		opts.numFrames, frameW, frameH, opts.output)
	return nil
}

func generateYUV(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color) error {

	outPath := yuv.AddSuffix(opts.output, frameW, frameH)
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()

	for i := range opts.numFrames {
		grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
			mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
		if err != nil {
			return err
		}
		frame, err := yuv.BuildFrame(grid, colors)
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		frame.Width = frameW
		frame.Height = frameH
		if _, err := f.Write(frame.YUV420Bytes()); err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
	}

	fmt.Fprintf(os.Stderr, "Wrote %d frame(s) %dx%d to %s\n", opts.numFrames, frameW, frameH, outPath)
	return nil
}

func generateFormattedImages(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	ext := strings.ToLower(filepath.Ext(opts.output))
	isJPEG := ext == ".jpg" || ext == ".jpeg"

	for i := range opts.numFrames {
		grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
			mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
		if err != nil {
			return err
		}
		frame, err := yuv.BuildFrame(grid, colors)
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		frame.Width = frameW
		frame.Height = frameH
		path := fmt.Sprintf(opts.output, i)
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		if isJPEG {
			err = yuv.WriteJPEGCS(f, frame, opts.jpegQual, cs, rng)
		} else {
			err = yuv.WritePNGCS(f, frame, cs, rng)
		}
		f.Close()
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
	}

	fmt.Fprintf(os.Stderr, "Wrote %d frames %dx%d to %s\n",
		opts.numFrames, frameW, frameH, opts.output)
	return nil
}

func generateNumberedImages(opts *options, frameW, frameH, mbWidth, mbHeight int,
	bg, fg yuv.Color, patGrid *yuv.Grid, patColors yuv.ColorMap, tiled bool,
	textScale int, textBg *yuv.Color, cs yuv.ColorSpace, rng yuv.Range) error {

	ext := strings.ToLower(filepath.Ext(opts.output))
	isJPEG := ext == ".jpg" || ext == ".jpeg"

	for i := range opts.numFrames {
		grid, colors, err := buildFrameGrid(opts.startFrame+i, patGrid, patColors,
			mbWidth, mbHeight, textScale, opts.fps, opts.dropFrame, opts.text, bg, fg, textBg, tiled)
		if err != nil {
			return err
		}
		frame, err := yuv.BuildFrame(grid, colors)
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		frame.Width = frameW
		frame.Height = frameH

		path := opts.output
		if opts.numFrames > 1 {
			stem := strings.TrimSuffix(opts.output, filepath.Ext(opts.output))
			width := max(len(fmt.Sprintf("%d", opts.numFrames-1)), 4)
			path = fmt.Sprintf("%s_%0*d%s", stem, width, i, ext)
		}

		f, err := os.Create(path)
		if err != nil {
			return err
		}
		if isJPEG {
			err = yuv.WriteJPEGCS(f, frame, opts.jpegQual, cs, rng)
		} else {
			err = yuv.WritePNGCS(f, frame, cs, rng)
		}
		f.Close()
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
	}

	fmt.Fprintf(os.Stderr, "Wrote %d frame(s) %dx%d to %s\n", opts.numFrames, frameW, frameH, opts.output)
	return nil
}
