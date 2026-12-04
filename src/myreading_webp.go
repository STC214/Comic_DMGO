package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/image/webp"
)

const webPAnimationFlag = 0x02

func isAnimatedWebPHeader(header []byte) bool {
	return len(header) >= 21 && string(header[:4]) == "RIFF" &&
		string(header[8:16]) == "WEBPVP8X" && header[20]&webPAnimationFlag != 0
}

func webPUint24(b []byte) int {
	return int(b[0]) | int(b[1])<<8 | int(b[2])<<16
}

func eachWebPChunk(data []byte, visit func(string, []byte, []byte) error) error {
	for len(data) > 0 {
		if len(data) < 8 {
			return errors.New("incomplete WebP chunk header")
		}
		size := int64(binary.LittleEndian.Uint32(data[4:8]))
		end := 8 + size + size%2
		if end > int64(len(data)) {
			return errors.New("incomplete WebP chunk")
		}
		if err := visit(string(data[:4]), data[8:8+size], data[:end]); err != nil {
			return err
		}
		data = data[end:]
	}
	return nil
}

// Validate the original animation, without converting it or requiring the
// still-image decoder to understand ANMF as a top-level image.
func validateMyreadingWebPAnimation(data []byte) error {
	if !isAnimatedWebPHeader(data) || int64(binary.LittleEndian.Uint32(data[4:8])) != int64(len(data))-8 {
		return errors.New("incomplete or invalid WebP RIFF container")
	}
	var width, height, frames int
	var pixels int64
	animation := false
	err := eachWebPChunk(data[12:], func(kind string, payload, _ []byte) error {
		switch kind {
		case "VP8X":
			if width != 0 || len(payload) != 10 || payload[0]&webPAnimationFlag == 0 {
				return errors.New("invalid animated WebP canvas")
			}
			width, height = 1+webPUint24(payload[4:7]), 1+webPUint24(payload[7:10])
			if int64(width)*int64(height) > maxComicImagePixels {
				return errors.New("animated WebP exceeds canvas pixel limit")
			}
		case "ANIM":
			if width == 0 || animation || len(payload) != 6 {
				return errors.New("invalid WebP animation header")
			}
			animation = true
		case "ANMF":
			if !animation || len(payload) < 16 {
				return errors.New("invalid WebP animation frame")
			}
			x, y := 2*webPUint24(payload[:3]), 2*webPUint24(payload[3:6])
			w, h := 1+webPUint24(payload[6:9]), 1+webPUint24(payload[9:12])
			frames++
			pixels += int64(w) * int64(h)
			if x+w > width || y+h > height || frames > 512 || pixels > maxComicImagePixels {
				return errors.New("animated WebP frame exceeds bounds or pixel limit")
			}
			if err := validateWebPFrame(payload[16:], w, h); err != nil {
				return fmt.Errorf("WebP frame %d: %w", frames, err)
			}
		case "VP8 ", "VP8L", "ALPH":
			return errors.New("unexpected top-level image chunk in animated WebP")
		}
		return nil
	})
	if err == nil && frames == 0 {
		return errors.New("animated WebP has no frames")
	}
	return err
}

func validateWebPFrame(chunks []byte, width, height int) error {
	var alpha, imageChunk []byte
	if err := eachWebPChunk(chunks, func(kind string, _, raw []byte) error {
		switch kind {
		case "ALPH":
			if alpha != nil || imageChunk != nil {
				return errors.New("duplicate or misplaced WebP frame alpha")
			}
			alpha = raw
		case "VP8 ", "VP8L":
			if imageChunk != nil || (alpha != nil && kind == "VP8L") {
				return errors.New("invalid WebP frame bitstream layout")
			}
			imageChunk = raw
		}
		return nil
	}); err != nil {
		return err
	}
	if imageChunk == nil {
		return errors.New("missing WebP frame bitstream")
	}
	// Check bitstream dimensions before Decode, so a small declared frame
	// cannot select a larger pixel allocation in the decoder.
	cfg, err := webp.DecodeConfig(webPFrameReader(nil, imageChunk, width, height))
	if err != nil || cfg.Width != width || cfg.Height != height {
		return errors.New("WebP bitstream dimensions do not match its frame")
	}
	_, err = webp.Decode(webPFrameReader(alpha, imageChunk, width, height))
	return err
}

func webPFrameReader(alpha, imageChunk []byte, width, height int) io.Reader {
	header := []byte("RIFF\x00\x00\x00\x00WEBP")
	if alpha != nil {
		header = append(header, []byte("VP8X\x0a\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x00\x00\x00")...)
		for i := 0; i < 3; i++ {
			header[24+i] = byte((width - 1) >> (8 * i))
			header[27+i] = byte((height - 1) >> (8 * i))
		}
	}
	binary.LittleEndian.PutUint32(header[4:8], uint32(len(header)-8+len(alpha)+len(imageChunk)))
	return io.MultiReader(bytes.NewReader(header), bytes.NewReader(alpha), bytes.NewReader(imageChunk))
}
