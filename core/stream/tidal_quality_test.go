package stream_test

import (
	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/conf/configtest"
	"github.com/navidrome/navidrome/core/stream"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("TidalQualityFor", func() {
	BeforeEach(func() {
		DeferCleanup(configtest.SetupConfig())
		conf.Server.Tidal.DefaultQuality = "HI_RES_LOSSLESS"
	})

	DescribeTable("maps transcoding requests onto a Tidal quality",
		func(req stream.Request, want string) {
			Expect(stream.TidalQualityFor(req)).To(Equal(want))
		},
		Entry("no transcoding: best available", stream.Request{}, "HI_RES_LOSSLESS"),
		Entry("raw", stream.Request{Format: "raw"}, "HI_RES_LOSSLESS"),
		Entry("mp3 on mobile data", stream.Request{Format: "mp3", BitRate: 128}, "HIGH"),
		Entry("opus", stream.Request{Format: "opus", BitRate: 192}, "HIGH"),
		Entry("flac, no limits", stream.Request{Format: "flac"}, "HI_RES_LOSSLESS"),
		Entry("flac limited to 48 kHz", stream.Request{Format: "flac", SampleRate: 48000}, "LOSSLESS"),
		Entry("flac limited to 16 bits", stream.Request{Format: "flac", BitDepth: 16}, "LOSSLESS"),
	)
})
