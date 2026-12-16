package decoder

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
)

// ctb16SPS returns the fields of an SPS that finishSliceHeader reads: the
// picture size, with 16x16 CTBs.
func ctb16SPS(width, height uint32) *hevc.SPS {
	return &hevc.SPS{
		PicWidthInLumaSamples:            width,
		PicHeightInLumaSamples:           height,
		Log2MinLumaCodingBlockSizeMinus3: 1,
	}
}

// sliceHeaderTail is the part of a slice segment header that finishSliceHeader
// parses. A nil field is left out of the bitstream.
type sliceHeaderTail struct {
	numEntryPointOffsets *uint
	offsetLenMinus1      uint
	offsets              []uint
	extLength            *uint
	extBytes             int
	alignment            bool
}

func (h sliceHeaderTail) bytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := bits.NewEBSPWriter(&buf)
	if h.numEntryPointOffsets != nil {
		w.WriteExpGolomb(*h.numEntryPointOffsets)
		if *h.numEntryPointOffsets > 0 {
			w.WriteExpGolomb(h.offsetLenMinus1)
			for _, o := range h.offsets {
				w.Write(o, int(h.offsetLenMinus1)+1)
			}
		}
	}
	if h.extLength != nil {
		w.WriteExpGolomb(*h.extLength)
		for range h.extBytes {
			w.Write(0xa5, 8)
		}
	}
	if h.alignment {
		w.WriteRbspTrailingBits()
	} else {
		w.StuffByteWithZeros()
	}
	if err := w.AccError(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func ptr(v uint) *uint { return &v }

// sequence returns n entry_point_offset_minus1 values, all 9.
func sequence(n int) []uint {
	s := make([]uint, n)
	for i := range s {
		s[i] = 9
	}
	return s
}

// TestFinishSliceHeaderBoundsCounts covers the two counts at the end of a slice
// segment header. Both are ue(v), so a few corrupt bits can declare about 2^32
// entries, and the reader returns zeros without error once it is past the end of
// the NAL unit: a count left unchecked cost seconds of CPU and, for the entry
// points, a multi-gigabyte allocation before the decode failed (issue #24).
func TestFinishSliceHeaderBoundsCounts(t *testing.T) {
	wpp := &hevc.PPS{EntropyCodingSyncEnabledFlag: true}
	tiles2x2 := &hevc.PPS{TilesEnabledFlag: true, NumTileColumnsMinus1: 1, NumTileRowsMinus1: 1}
	tiles2x2WPP := &hevc.PPS{TilesEnabledFlag: true, EntropyCodingSyncEnabledFlag: true,
		NumTileColumnsMinus1: 1, NumTileRowsMinus1: 1}
	ext := &hevc.PPS{SliceSegmentHeaderExtensionPresentFlag: true}

	cases := []struct {
		name    string
		sps     *hevc.SPS
		pps     *hevc.PPS
		tail    sliceHeaderTail
		want    []int
		wantErr string
	}{
		{
			name: "WPP, one entry point per CTB row after the first",
			sps:  ctb16SPS(128, 64), pps: wpp,
			tail: sliceHeaderTail{numEntryPointOffsets: ptr(3), offsetLenMinus1: 7,
				offsets: []uint{9, 19, 29}, alignment: true},
			want: []int{10, 30, 60},
		},
		{
			name: "WPP, an entry point for a CTB row the picture does not have",
			sps:  ctb16SPS(128, 64), pps: wpp,
			tail: sliceHeaderTail{numEntryPointOffsets: ptr(4), offsetLenMinus1: 7,
				offsets: sequence(4), alignment: true},
			wantErr: "num_entry_point_offsets 4 exceeds 3",
		},
		{
			name: "tiles, an entry point for a tile the picture does not have",
			sps:  ctb16SPS(128, 64), pps: tiles2x2,
			tail: sliceHeaderTail{numEntryPointOffsets: ptr(4), offsetLenMinus1: 7,
				offsets: sequence(4), alignment: true},
			wantErr: "num_entry_point_offsets 4 exceeds 3",
		},
		{
			// With both, the limit is per CTB row of each tile column, not per
			// tile: 2 columns of 4 CTB rows give 8 substreams, not 4.
			name: "tiles and WPP, one entry point per CTB row of each tile column",
			sps:  ctb16SPS(128, 64), pps: tiles2x2WPP,
			tail: sliceHeaderTail{numEntryPointOffsets: ptr(7), offsetLenMinus1: 7,
				offsets: sequence(7), alignment: true},
			want: []int{10, 20, 30, 40, 50, 60, 70},
		},
		{
			name: "tiles and WPP, one entry point too many",
			sps:  ctb16SPS(128, 64), pps: tiles2x2WPP,
			tail: sliceHeaderTail{numEntryPointOffsets: ptr(8), offsetLenMinus1: 7,
				offsets: sequence(8), alignment: true},
			wantErr: "num_entry_point_offsets 8 exceeds 7",
		},
		{
			// A tall picture allows the count, but the offsets cannot fit in
			// what is left of the NAL unit.
			name: "more entry points than the bits left can hold",
			sps:  ctb16SPS(64, 4096), pps: wpp,
			tail:    sliceHeaderTail{numEntryPointOffsets: ptr(255), offsetLenMinus1: 31},
			wantErr: "num_entry_point_offsets 255 of 32 bits each exceeds the",
		},
		{
			name: "header extension at the limit",
			sps:  ctb16SPS(128, 64), pps: ext,
			tail: sliceHeaderTail{extLength: ptr(256), extBytes: 256, alignment: true},
		},
		{
			name: "header extension one byte over the limit",
			sps:  ctb16SPS(128, 64), pps: ext,
			tail:    sliceHeaderTail{extLength: ptr(257), extBytes: 257, alignment: true},
			wantErr: "slice_segment_header_extension_length 257 exceeds 256",
		},
		{
			name: "header extension longer than the NAL unit",
			sps:  ctb16SPS(128, 64), pps: ext,
			tail:    sliceHeaderTail{extLength: ptr(10), extBytes: 2},
			wantErr: "slice_segment_header_extension_data_byte: EOF",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			nalu := c.tail.bytes(t)
			got, err := finishSliceHeader(bits.NewEBSPReaderFromSlice(nalu), nalu, c.sps, c.pps)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("entry points = %v, want %v", got, c.want)
			}
		})
	}
}

// TestFinishSliceHeaderEntryPointsRunPastTheEnd covers the read error check
// after the entry point offsets. The bits-left limit counts emulation prevention
// bytes, so offsets that pass it can still run past the end of the payload: here
// 32 bits remain in the NAL unit, but one of the four bytes is an emulation
// prevention byte, so a 32-bit offset finds only 24.
func TestFinishSliceHeaderEntryPointsRunPastTheEnd(t *testing.T) {
	var buf bytes.Buffer
	w := bits.NewEBSPWriter(&buf)
	w.Write(0b11, 2) // stands in for the fields before, so the tail ends on a byte
	w.WriteExpGolomb(1)
	w.WriteExpGolomb(31)
	if err := w.AccError(); err != nil {
		t.Fatal(err)
	}
	nalu := append(buf.Bytes(), 0x00, 0x00, 0x03, 0x00)

	r := bits.NewEBSPReaderFromSlice(nalu)
	r.Read(2)
	_, err := finishSliceHeader(r, nalu, ctb16SPS(128, 64), &hevc.PPS{EntropyCodingSyncEnabledFlag: true})
	if want := "entry_point_offset_minus1: EOF"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want one containing %q", err, want)
	}
}
