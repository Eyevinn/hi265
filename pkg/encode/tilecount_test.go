package encode

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/hevc"
)

// A PPS codes its tile counts as ue(v), so a few corrupt bits can declare about
// 2^32 tile columns or rows, and the uniform tile sizes were a slice of that
// length, allocated before the grid was checked. Spec 7.4.3.3.1 allows at most
// one tile column per CTB column and one tile row per CTB row.

// tileCountWidth and tileCountHeight make a picture of 8x4 CTBs.
const tileCountWidth, tileCountHeight = 128, 64

// largestTileCount is the most tile columns or rows a ue(v) can code: a
// num_tile_columns_minus1 of 2^32-2.
const largestTileCount = 1<<32 - 1

// tileCount returns n as an int, skipping the test where an int cannot hold it:
// largestTileCount does not fit one on a 32-bit platform.
func tileCount(t *testing.T, n uint64) int {
	t.Helper()
	if n > math.MaxInt {
		t.Skipf("a count of %d does not fit an int here", n)
	}
	return int(n)
}

// tileCountParamSets returns hi265's VPS, SPS and a PPS with a uniform grid of
// cols x rows tiles as Annex-B, with the SPS and PPS parsed back. generatePPS
// writes whatever counts it is given; only EncodeParams checks them.
func tileCountParamSets(t *testing.T, cols, rows int) (annexB []byte, sps *hevc.SPS, pps *hevc.PPS) {
	t.Helper()
	var buf bytes.Buffer
	WriteNALU(&buf, naluVPS, generateVPS())
	WriteNALU(&buf, naluSPS, generateSPS(tileCountWidth, tileCountHeight, yuv.BT601, yuv.LimitedRange, false))
	WriteNALU(&buf, naluPPS, generatePPS(26, cols, rows, false, -1))
	_, _, _, sps, pps = parseParamSets(t, buf.Bytes())
	return buf.Bytes(), sps, pps
}

// TestDecoderRefusesTileCountOutsidePicture decodes a 2x1-tiled IDR against a
// PPS that declares other tile counts. The slice headers do not depend on the
// count, so the decoder reaches the tile grid. Measured before the check: 2^28
// columns took 0.47 s and 4 GiB before the grid was refused, and the allocation
// grows with the count, to about 64 GiB at the largest a ue(v) can code.
func TestDecoderRefusesTileCountOutsidePicture(t *testing.T) {
	grid, colors := yuv.SolidGrid(tileCountWidth, tileCountHeight, yuv.Color{Y: 200, Cb: 100, Cr: 160})
	idr, err := GenerateIDR(EncodeParams{Width: tileCountWidth, Height: tileCountHeight, TileCols: 2},
		grid, colors)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		cols, rows uint64
		wantErr    string
	}{
		{"the grid the slices were coded with", 2, 1, ""},
		{"a column more than CTBs", 9, 1, "num_tile_columns_minus1 8: the picture is 8 CTBs wide"},
		{"a row more than CTBs", 2, 5, "num_tile_rows_minus1 4: the picture is 4 CTBs high"},
		{"2^20 columns", 1 << 20, 1, "num_tile_columns_minus1 1048575"},
		{"2^20 rows", 2, 1 << 20, "num_tile_rows_minus1 1048575"},
		{"largest column count", largestTileCount, 1, "num_tile_columns_minus1 4294967294"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, _, _ := tileCountParamSets(t, tileCount(t, tc.cols), tileCount(t, tc.rows))
			n, err := decodeNoPanic(t, append(prefix, idr...))
			if tc.wantErr == "" {
				if err != nil || n != 1 {
					t.Fatalf("got %d frames, err %v; want 1 frame", n, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %d frames, err %v; want an error containing %q", n, err, tc.wantErr)
			}
		})
	}
}

// TestExternalPPSTileCountOutsidePictureIsRefused covers the writers that take
// an external PPS, which build their tile grid the same way the decoder does.
func TestExternalPPSTileCountOutsidePictureIsRefused(t *testing.T) {
	_, sps, pps := tileCountParamSets(t, tileCount(t, largestTileCount), 1)
	want := "num_tile_columns_minus1 4294967294"
	if _, err := EncodeGrayIDRSliceFromSPSPPS(sps, pps); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("EncodeGrayIDRSliceFromSPSPPS: err %v, want one containing %q", err, want)
	}
	if _, err := EncodePSkipSliceFromSPSPPS(sps, pps, 1); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("EncodePSkipSliceFromSPSPPS: err %v, want one containing %q", err, want)
	}
}

// TestEncodeParamsTileCountOutsidePictureIsRefused covers the generators' own
// tile grid. The parameter set writer refused nothing, so a 9x1 grid over 8 CTB
// columns gave a PPS that no conforming stream carries, and only the slice
// writer failed, on a tile of width 0.
func TestEncodeParamsTileCountOutsidePictureIsRefused(t *testing.T) {
	grid, colors := yuv.SolidGrid(tileCountWidth, tileCountHeight, yuv.Color{Y: 200, Cb: 100, Cr: 160})
	for _, tc := range []struct {
		cols, rows int
		want       string
	}{
		{9, 1, "9x1 tiles over 8x4 CTBs"},
		{1, 5, "1x5 tiles over 8x4 CTBs"},
		{1 << 30, 1, "1073741824x1 tiles over 8x4 CTBs"},
	} {
		p := EncodeParams{Width: tileCountWidth, Height: tileCountHeight, TileCols: tc.cols, TileRows: tc.rows}
		if _, err := GenerateVPSSPSPPS(p); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("GenerateVPSSPSPPS(%dx%d tiles): err %v, want one containing %q", tc.cols, tc.rows, err, tc.want)
		}
		if _, err := GenerateIDR(p, grid, colors); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("GenerateIDR(%dx%d tiles): err %v, want one containing %q", tc.cols, tc.rows, err, tc.want)
		}
	}

	// One tile per CTB is the most the picture allows, and must still work.
	p := EncodeParams{Width: tileCountWidth, Height: tileCountHeight, TileCols: 8, TileRows: 4}
	paramSets, err := GenerateVPSSPSPPS(p)
	if err != nil {
		t.Fatal(err)
	}
	idr, err := GenerateIDR(p, grid, colors)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decodeNoPanic(t, append(paramSets, idr...)); err != nil || n != 1 {
		t.Fatalf("8x4 tiles: got %d frames, err %v; want 1 frame", n, err)
	}
}
