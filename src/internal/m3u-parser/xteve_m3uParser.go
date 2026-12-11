package m3u

// makeInterfaceFromM3UOriginal is kept for compatibility. The original and
// optimized parsers diverged (names, attributes, quoting), so both entry
// points now run the single implementation in
// xteve_m3uParser_optimized.go, whatever the playlist size.
func makeInterfaceFromM3UOriginal(byteStream []byte) (allChannels []interface{}, err error) {
	return MakeInterfaceFromM3U(byteStream)
}
