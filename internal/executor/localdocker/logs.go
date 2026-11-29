package localdocker

import (
	"encoding/binary"
	"fmt"
	"io"
)

// demux strips the Engine API's stream framing from a non-TTY container log:
// each frame is a header of [stream, 0, 0, 0, size as 4 bytes big endian]
// followed by that many bytes. stdout and stderr are merged in arrival order.
type demux struct {
	src       io.ReadCloser
	remaining uint32
}

func (d *demux) Read(p []byte) (int, error) {
	for d.remaining == 0 {
		var header [8]byte
		if _, err := io.ReadFull(d.src, header[:]); err != nil {
			// A clean end falls between frames. io.ReadFull reports a cut
			// header as ErrUnexpectedEOF, which is passed on.
			return 0, err
		}
		if header[0] > 2 || header[1] != 0 || header[2] != 0 || header[3] != 0 {
			return 0, fmt.Errorf("local-docker: malformed log frame")
		}
		d.remaining = binary.BigEndian.Uint32(header[4:])
	}
	if uint64(len(p)) > uint64(d.remaining) {
		p = p[:d.remaining]
	}
	n, err := d.src.Read(p)
	d.remaining -= uint32(n)
	if err == io.EOF && d.remaining > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (d *demux) Close() error { return d.src.Close() }
