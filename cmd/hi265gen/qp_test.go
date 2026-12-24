package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
)

// TestQPIsWrittenAsGiven checks that -qp, which is absolute, reaches the PPS as
// init_qp_minus26 = QP − 26 at both ends of the 8-bit range. -qp 0 used to
// encode at QP 26, because the library read a QP of 0 as its default.
func TestQPIsWrittenAsGiven(t *testing.T) {
	for _, qp := range []int{0, 1, 26, 51} {
		out := filepath.Join(t.TempDir(), "qp.265")
		if err := run([]string{appName, "-smpte", "-w", "64", "-h", "32", "-qp", strconv.Itoa(qp),
			"-o", out}); err != nil {
			t.Fatalf("-qp %d: %v", qp, err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var initQPMinus26 *int
		spsMap := make(map[uint32]*hevc.SPS)
		for _, nalu := range avc.ExtractNalusFromByteStream(data) {
			switch hevc.GetNaluType(nalu[0]) {
			case hevc.NALU_SPS:
				sps, err := hevc.ParseSPSNALUnit(nalu)
				if err != nil {
					t.Fatalf("-qp %d: parse SPS: %v", qp, err)
				}
				spsMap[uint32(sps.SpsID)] = sps
			case hevc.NALU_PPS:
				pps, err := hevc.ParsePPSNALUnit(nalu, spsMap)
				if err != nil {
					t.Fatalf("-qp %d: parse PPS: %v", qp, err)
				}
				v := int(pps.InitQpMinus26)
				initQPMinus26 = &v
			}
		}
		if initQPMinus26 == nil {
			t.Fatalf("-qp %d: no PPS in the output", qp)
		}
		if *initQPMinus26 != qp-26 {
			t.Errorf("-qp %d: init_qp_minus26 = %d, want %d", qp, *initQPMinus26, qp-26)
		}
	}
}

// TestQPOutsideRangeIsRefused checks that -qp is held to 0..51, the QP range of
// the 8-bit video hi265gen writes.
func TestQPOutsideRangeIsRefused(t *testing.T) {
	for _, qp := range []string{"-1", "52"} {
		out := filepath.Join(t.TempDir(), "qp.265")
		err := run([]string{appName, "-smpte", "-w", "64", "-h", "32", "-qp", qp, "-o", out})
		if want := "QP must be 0-51, got " + qp; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("-qp %s: err %v, want one containing %q", qp, err, want)
		}
	}
}
