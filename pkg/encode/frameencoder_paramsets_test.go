package encode

import (
	"bytes"
	"strings"
	"testing"
)

// FrameEncoder's parameter set methods had no error return, so they wrote
// whatever they were given: a tile grid the picture cannot hold, a QP outside
// 0..51, tiles combined with WPP, or a frame size that is not a whole number of
// coding blocks. GenerateVPSSPSPPS refused all of those for the same encoder.

// TestFrameEncoderParamSetsRefuseWhatGenerateRefuses checks that each method
// refuses what GenerateVPSSPSPPS refuses and, when it does, writes nothing.
// Before the change, EncodeVPSSPSPPS wrote 68 or 69 bytes for every case here.
func TestFrameEncoderParamSetsRefuseWhatGenerateRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enc     FrameEncoder
		wantErr string
		inSPS   bool // the SPS carries only the frame size, so only that is refused there
	}{
		{"9 tile columns over 8 CTB columns", FrameEncoder{Width: 128, Height: 64, TileCols: 9},
			"9x1 tiles over 8x4 CTBs", false},
		{"5 tile rows over 4 CTB rows", FrameEncoder{Width: 128, Height: 64, TileRows: 5},
			"1x5 tiles over 8x4 CTBs", false},
		{"2^30 tile columns", FrameEncoder{Width: 128, Height: 64, TileCols: 1 << 30},
			"1073741824x1 tiles over 8x4 CTBs", false},
		{"tiles with WPP", FrameEncoder{Width: 128, Height: 64, TileCols: 2, WPP: true},
			"tiles combined with wavefront parallel processing", false},
		{"QP 52", FrameEncoder{Width: 128, Height: 64, QPMinus26: 26}, "QPMinus26 26 is outside -26..25", false},
		{"QP -1", FrameEncoder{Width: 128, Height: 64, QPMinus26: -27}, "QPMinus26 -27 is outside -26..25", false},
		{"width not a multiple of 8", FrameEncoder{Width: 100, Height: 64}, "frame size 100x64", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := GenerateVPSSPSPPS(tc.enc.encodeParams()); err == nil ||
				!strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("GenerateVPSSPSPPS: err %v, want one containing %q", err, tc.wantErr)
			}

			buf := bytes.NewBufferString("already written")
			err := tc.enc.EncodeVPSSPSPPS(buf)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("EncodeVPSSPSPPS: err %v, want one containing %q", err, tc.wantErr)
			}
			if buf.String() != "already written" {
				t.Errorf("EncodeVPSSPSPPS added %d bytes to buf after refusing",
					buf.Len()-len("already written"))
			}

			pps, err := tc.enc.PPSNALUs()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || pps != nil {
				t.Errorf("PPSNALUs: %d NALUs, err %v; want none and an error containing %q",
					len(pps), err, tc.wantErr)
			}

			sps, err := tc.enc.SPSNALUs()
			switch {
			case tc.inSPS && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || sps != nil):
				t.Errorf("SPSNALUs: %d NALUs, err %v; want none and an error containing %q",
					len(sps), err, tc.wantErr)
			case !tc.inSPS && (err != nil || len(sps) != 1):
				t.Errorf("SPSNALUs: %d NALUs, err %v; want one", len(sps), err)
			}
		})
	}
}

// TestFrameEncoderParamSetsMatchGenerate checks that what the methods do write
// is GenerateVPSSPSPPS's output, whether as Annex-B or as the separate NALUs an
// MP4 sample entry takes.
func TestFrameEncoderParamSetsMatchGenerate(t *testing.T) {
	for _, enc := range []FrameEncoder{
		{},                                       // 16x16 at QP 26: the defaults
		{Width: 128, Height: 64, QPMinus26: 14},  // QP 40
		{Width: 128, Height: 64, QPMinus26: -26}, // QP 0
		{Width: 128, Height: 64, TileCols: 8, TileRows: 4}, // one tile per CTB, the most the picture holds
		{Width: 128, Height: 64, WPP: true, Use8x8CU: true},
	} {
		want, err := GenerateVPSSPSPPS(enc.encodeParams())
		if err != nil {
			t.Fatalf("%+v: GenerateVPSSPSPPS: %v", enc, err)
		}

		var buf bytes.Buffer
		if err := enc.EncodeVPSSPSPPS(&buf); err != nil {
			t.Fatalf("%+v: EncodeVPSSPSPPS: %v", enc, err)
		}
		if !bytes.Equal(buf.Bytes(), want) {
			t.Errorf("%+v: EncodeVPSSPSPPS wrote % x, want % x", enc, buf.Bytes(), want)
		}

		sps, err := enc.SPSNALUs()
		if err != nil {
			t.Fatalf("%+v: SPSNALUs: %v", enc, err)
		}
		pps, err := enc.PPSNALUs()
		if err != nil {
			t.Fatalf("%+v: PPSNALUs: %v", enc, err)
		}
		var annexB []byte
		for _, nalus := range [][][]byte{enc.VPSNALUs(), sps, pps} {
			for _, nalu := range nalus {
				annexB = append(annexB, 0, 0, 0, 1)
				annexB = append(annexB, nalu...)
			}
		}
		if !bytes.Equal(annexB, want) {
			t.Errorf("%+v: VPSNALUs, SPSNALUs and PPSNALUs give % x, want % x", enc, annexB, want)
		}
	}
}
