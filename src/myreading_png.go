package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image/png"
	"io"
)

const myreadingPNGSignature = "\x89PNG\r\n\x1a\n"
const maxMyreadingAPNGFrames = 512

// Go's PNG decoder validates the default image, but treats APNG frame chunks
// as ancillary. Check those chunks and decode each frame separately.
func validateMyreadingPNGAnimation(file io.Reader, size int64, canvasWidth, canvasHeight int) error {
	invalid := errors.New("incomplete or invalid PNG animation")
	r := &io.LimitedReader{R: file, N: min(size, maxMyreadingImageBytes)}
	var signature [8]byte
	if _, err := io.ReadFull(r, signature[:]); err != nil || string(signature[:]) != myreadingPNGSignature {
		return invalid
	}
	var ihdr, palette, transparency []byte
	var frame *bytes.Buffer
	var frames, declared, sequence uint32
	var totalPixels int64
	var sawIDAT, defaultFrame, hasFrameData bool
	finish := func() error {
		if frames == 0 {
			return nil
		}
		if defaultFrame {
			if !sawIDAT {
				return invalid
			}
			return nil // The caller decodes the default image.
		}
		if frame == nil || !hasFrameData {
			return invalid
		}
		appendMyreadingPNGChunk(frame, "IEND", nil)
		if _, err := png.Decode(frame); err != nil {
			return fmt.Errorf("decode PNG animation frame %d: %w", frames, err)
		}
		return nil
	}
	readChunk := func(tag string, n uint32) ([]byte, error) {
		if int64(n)+4 > r.N {
			return nil, invalid
		}
		data := make([]byte, int(n))
		var checksum [4]byte
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, invalid
		}
		if _, err := io.ReadFull(r, checksum[:]); err != nil ||
			crc32.Update(crc32.ChecksumIEEE([]byte(tag)), crc32.IEEETable, data) != binary.BigEndian.Uint32(checksum[:]) {
			return nil, invalid
		}
		return data, nil
	}
	for {
		var head [8]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return invalid
		}
		n, tag := binary.BigEndian.Uint32(head[:4]), string(head[4:])
		switch tag {
		case "IHDR", "PLTE", "tRNS":
			if n > 768 || (tag == "IHDR" && n != 13) {
				return invalid
			}
			data, err := readChunk(tag, n)
			if err != nil {
				return err
			}
			switch tag {
			case "IHDR":
				ihdr = data
			case "PLTE":
				palette = data
			case "tRNS":
				transparency = data
			}
		case "acTL":
			if n != 8 || declared != 0 || sawIDAT {
				return invalid
			}
			data, err := readChunk(tag, n)
			if err != nil {
				return err
			}
			declared = binary.BigEndian.Uint32(data[:4])
			if declared == 0 || declared > maxMyreadingAPNGFrames {
				return invalid
			}
		case "fcTL":
			if n != 26 || declared == 0 || frames >= declared || ihdr == nil {
				return invalid
			}
			if err := finish(); err != nil {
				return err
			}
			data, err := readChunk(tag, n)
			if err != nil {
				return err
			}
			width, height := binary.BigEndian.Uint32(data[4:8]), binary.BigEndian.Uint32(data[8:12])
			x, y := binary.BigEndian.Uint32(data[12:16]), binary.BigEndian.Uint32(data[16:20])
			if binary.BigEndian.Uint32(data[:4]) != sequence || width == 0 || height == 0 ||
				uint64(x)+uint64(width) > uint64(canvasWidth) || uint64(y)+uint64(height) > uint64(canvasHeight) ||
				data[24] > 2 || data[25] > 1 {
				return invalid
			}
			sequence++
			frames++
			totalPixels += int64(width) * int64(height)
			if totalPixels > maxComicImagePixels {
				return errors.New("PNG animation exceeds total pixel limit")
			}
			defaultFrame, hasFrameData, frame = !sawIDAT, false, nil
			if defaultFrame {
				if frames != 1 || x != 0 || y != 0 || width != uint32(canvasWidth) || height != uint32(canvasHeight) {
					return invalid
				}
			} else {
				frame = bytes.NewBufferString(myreadingPNGSignature)
				header := append([]byte(nil), ihdr...)
				copy(header[:8], data[4:12])
				appendMyreadingPNGChunk(frame, "IHDR", header)
				if palette != nil {
					appendMyreadingPNGChunk(frame, "PLTE", palette)
				}
				if transparency != nil {
					appendMyreadingPNGChunk(frame, "tRNS", transparency)
				}
			}
		case "fdAT":
			if !sawIDAT || frame == nil || n < 4 {
				return invalid
			}
			data, err := readChunk(tag, n)
			if err != nil {
				return err
			}
			if binary.BigEndian.Uint32(data[:4]) != sequence {
				return invalid
			}
			sequence++
			hasFrameData = hasFrameData || len(data) > 4
			appendMyreadingPNGChunk(frame, "IDAT", data[4:])
		case "IEND":
			if n != 0 || !sawIDAT || frames != declared {
				return invalid
			}
			if _, err := readChunk(tag, n); err != nil {
				return err
			}
			return finish()
		default:
			if tag == "IDAT" {
				if frame != nil {
					return invalid
				}
				sawIDAT = true
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)+4); err != nil {
				return invalid
			}
		}
	}
}

func appendMyreadingPNGChunk(dst *bytes.Buffer, tag string, data []byte) {
	var field [4]byte
	binary.BigEndian.PutUint32(field[:], uint32(len(data)))
	dst.Write(field[:])
	dst.WriteString(tag)
	dst.Write(data)
	binary.BigEndian.PutUint32(field[:], crc32.Update(crc32.ChecksumIEEE([]byte(tag)), crc32.IEEETable, data))
	dst.Write(field[:])
}
