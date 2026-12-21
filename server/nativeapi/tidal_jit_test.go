package nativeapi

import (
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = DescribeTable("requestedTidalAlbums",
	func(target string, expected []int) {
		Expect(requestedTidalAlbums(httptest.NewRequest("GET", target, nil))).To(Equal(expected))
	},
	Entry("album detail", "/api/album/tidal-album-42", []int{42}),
	Entry("songs of an album", "/api/song?album_id=tidal-album-42&_start=0", []int{42}),
	Entry("songs of several albums", "/api/song?album_id=tidal-album-1&album_id=tidal-album-2&album_id=tidal-album-1", []int{1, 2}),
	Entry("local album", "/api/album/3KtQm9", nil),
	Entry("album list", "/api/album?name=x", nil),
	Entry("song detail", "/api/song/tidal-album-42", nil),
)
