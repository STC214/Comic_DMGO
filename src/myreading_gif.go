package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"image/gif"
	"io"
)

// Inspect frame dimensions and the trailer before DecodeAll allocates frames.
func validateMyreadingGIF(file io.ReadSeeker) error {
	invalid := errors.New("incomplete or invalid GIF container")
	r := bufio.NewReader(file)
	var header [13]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return invalid
	}
	skip := func(n int) bool {
		_, err := r.Discard(n)
		return err == nil
	}
	skipTable := func(flags byte) bool {
		return flags&0x80 == 0 || skip(3<<((flags&7)+1))
	}
	if !skipTable(header[10]) {
		return invalid
	}
	frames, pixels := 0, int64(0)
	for {
		tag, err := r.ReadByte()
		if err != nil {
			return invalid
		}
		switch tag {
		case 0x3b:
			if frames == 0 {
				return invalid
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return err
			}
			_, err := gif.DecodeAll(file)
			return err
		case 0x21:
			if !skip(1) {
				return invalid
			}
		case 0x2c:
			var desc [9]byte
			if _, err := io.ReadFull(r, desc[:]); err != nil || !skipTable(desc[8]) || !skip(1) {
				return invalid
			}
			w, h := binary.LittleEndian.Uint16(desc[4:6]), binary.LittleEndian.Uint16(desc[6:8])
			frames++
			pixels += int64(w) * int64(h)
			if w == 0 || h == 0 || frames > 512 || pixels > maxComicImagePixels {
				return errors.New("GIF exceeds frame or total pixel limit")
			}
		default:
			return invalid
		}
		for {
			n, err := r.ReadByte()
			if err != nil || !skip(int(n)) {
				return invalid
			}
			if n == 0 {
				break
			}
		}
	}
}
