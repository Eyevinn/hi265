package tiles

import (
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/hevc"
)

// maxUE is the largest value a ue(v) can code: what a corrupt PPS can put in
// num_tile_columns_minus1 or num_tile_rows_minus1.
const maxUE = 1<<32 - 2

// sps128x64 is a 128x64 picture in 16x16 CTBs: 8 CTB columns, 4 CTB rows.
var sps128x64 = &hevc.SPS{
	PicWidthInLumaSamples:            128,
	PicHeightInLumaSamples:           64,
	Log2MinLumaCodingBlockSizeMinus3: 1,
}

// TestFromPPSBoundsTileCounts covers the tile counts of a PPS against spec
// 7.4.3.3.1: at most one tile column per CTB column and one tile row per CTB
// row. Both counts are ue(v), and the uniform tile sizes were a slice of that
// length, allocated before anything looked at them: 2^28 columns cost 0.47 s and
// 4 GiB in the decoder before the grid was refused.
func TestFromPPSBoundsTileCounts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cols, rows uint // minus1 values, as the PPS codes them
		uniform    bool
		wantErr    string
	}{
		{"a tile per CTB, uniform", 7, 3, true, ""},
		{"a column more than CTBs, uniform", 8, 0, true, "num_tile_columns_minus1 8: the picture is 8 CTBs wide"},
		{"a row more than CTBs, uniform", 0, 4, true, "num_tile_rows_minus1 4: the picture is 4 CTBs high"},
		{"largest column count, uniform", maxUE, 0, true, "num_tile_columns_minus1 4294967294"},
		{"largest row count, uniform", 0, maxUE, true, "num_tile_rows_minus1 4294967294"},
		{"a column more than CTBs, explicit", 8, 0, false, "num_tile_columns_minus1 8"},
		{"a row more than CTBs, explicit", 0, 4, false, "num_tile_rows_minus1 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pps := &hevc.PPS{
				TilesEnabledFlag:     true,
				NumTileColumnsMinus1: tc.cols,
				NumTileRowsMinus1:    tc.rows,
				UniformSpacingFlag:   tc.uniform,
			}
			if !tc.uniform {
				// One CTB per tile, as many sizes as the PPS would carry; the
				// count must be refused before they are looked at.
				pps.ColumnWidthMinus1 = make([]uint, tc.cols)
				pps.RowHeightMinus1 = make([]uint, tc.rows)
			}
			g, err := FromPPS(sps128x64, pps)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if want := int(tc.cols+1) * int(tc.rows+1); g.NumTiles() != want {
					t.Errorf("NumTiles = %d, want %d", g.NumTiles(), want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestUniformSizesRefusesCountsOutsideCTBs covers the precondition UniformSizes
// now checks for its other callers: between one tile and one tile per CTB.
func TestUniformSizesRefusesCountsOutsideCTBs(t *testing.T) {
	for _, n := range []int{0, -1, 9, 1 << 30} {
		if sizes, err := UniformSizes(8, n); err == nil {
			t.Errorf("UniformSizes(8, %d) = %d sizes, want error", n, len(sizes))
		}
	}
	if sizes, err := UniformSizes(8, 8); err != nil || len(sizes) != 8 {
		t.Errorf("UniformSizes(8, 8) = %v, %v; want 8 sizes of 1", sizes, err)
	}
}
