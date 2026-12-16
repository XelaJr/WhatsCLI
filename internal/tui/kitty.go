package tui

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/draw"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"

	"github.com/gdamore/tcell/v2"
)

// Only locally re-encoded pixels enter an APC. This drops metadata and
// eliminates the need for plaintext files, even for full-size photographs.
// https://sw.kovidgoyal.net/kitty/graphics-protocol/
type terminalImage struct {
	size   image.Point
	data   []byte
	rgb    bool        // packed RGB24 (f=24) for local opaque photos
	rgba   bool        // packed RGBA32 (f=32) for local large transparent images
	pixels *image.RGBA // decoded source for cell, Sixel and iTerm2 renderers
}

type imageBuffer struct {
	ctx context.Context
	bytes.Buffer
}

func (b *imageBuffer) Write(data []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.Buffer.Write(data)
}

var (
	zlibPool = sync.Pool{
		New: func() any {
			w, _ := zlib.NewWriterLevel(io.Discard, zlib.BestSpeed)
			return w
		},
	}
	pngEncBufPool = &syncPNGPool{}
)

type syncPNGPool struct{ pool sync.Pool }

func (p *syncPNGPool) Get() *png.EncoderBuffer {
	if b, ok := p.pool.Get().(*png.EncoderBuffer); ok {
		return b
	}
	return nil
}

func (p *syncPNGPool) Put(b *png.EncoderBuffer) {
	p.pool.Put(b)
}

func isRemoteTTY() bool {
	return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != ""
}

func encodeTerminalImage(ctx context.Context, src image.Image) *terminalImage {
	return encodeTerminalImageHint(ctx, src, false)
}

func encodeTerminalImageHint(ctx context.Context, src image.Image, knownOpaque bool) *terminalImage {
	if src == nil || ctx.Err() != nil {
		return nil
	}
	local := !isRemoteTTY()
	// Convert JPEG and lossy WebP in one parallel pass.
	// Small images and remote terminals benefit from compression. Locally,
	// sending large photos as RGB24 and large transparent stickers as RGBA32
	// avoids full-resolution PNG encode and decode on both sides.
	switch img := src.(type) {
	case *image.YCbCr:
		size := img.Rect.Size()
		nPix := size.X * size.Y
		if local && nPix*4 > burstBytes {
			rgb := ycbcrToRGB24(ctx, img)
			if rgb == nil {
				return nil
			}
			return &terminalImage{size: size, data: rgb, rgb: true}
		}
		rgb := ycbcrToRGB24(ctx, img)
		if rgb == nil {
			return nil
		}
		data := fastEncodePNGRGB24(ctx, size.X, size.Y, rgb)
		if data == nil {
			return nil
		}
		return &terminalImage{size: size, data: data}
	case *image.NYCbCrA:
		// WebP supplies straight alpha. Preserve color at translucent
		// edges without a lossy premultiply/unpremultiply round trip.
		size := img.Rect.Size()
		nPix := size.X * size.Y
		nrgba := nycbcraToNRGBA(ctx, img)
		if nrgba == nil {
			return nil
		}
		if local && nPix*4 > burstBytes {
			return &terminalImage{size: size, data: nrgba, rgba: true}
		}
		data := fastEncodePNGNRGBA(ctx, size.X, size.Y, nrgba, size.X*4)
		if data == nil {
			return nil
		}
		return &terminalImage{size: size, data: data}
	case *image.RGBA:
		size := img.Rect.Size()
		if knownOpaque || rgbaOpaque(img) {
			data := fastEncodePNGRGBAOpaque(ctx, img)
			if data == nil {
				return nil
			}
			return &terminalImage{size: size, data: data}
		}
		data := fastEncodePNGRGBAPremul(ctx, img)
		if data == nil {
			return nil
		}
		return &terminalImage{size: size, data: data}
	case *image.NRGBA:
		size := img.Rect.Size()
		data := fastEncodePNGNRGBA(ctx, size.X, size.Y, img.Pix, img.Stride)
		if data == nil {
			return nil
		}
		return &terminalImage{size: size, data: data}
	}
	b := imageBuffer{ctx: ctx}
	enc := png.Encoder{CompressionLevel: png.BestSpeed, BufferPool: pngEncBufPool}
	if enc.Encode(&b, src) != nil || ctx.Err() != nil {
		return nil
	}
	return &terminalImage{size: src.Bounds().Size(), data: b.Bytes()}
}

func ycbcrToRGB24(ctx context.Context, src *image.YCbCr) []byte {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	out := make([]byte, w*h*3)
	sx, _, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		rgba := image.NewRGBA(src.Rect)
		draw.Draw(rgba, src.Rect, src, src.Rect.Min, draw.Src)
		if ctx.Err() != nil {
			return nil
		}
		for i, j := 0, 0; i < len(rgba.Pix); i, j = i+4, j+3 {
			out[j], out[j+1], out[j+2] = rgba.Pix[i], rgba.Pix[i+1], rgba.Pix[i+2]
		}
		return out
	}
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	cBase := minX >> sx
	rowStride := w * 3
	if !parallelRows(ctx, h, w*h, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			syIdx := minY + dy
			yRow := src.Y[src.YOffset(minX, syIdx):]
			cOff := src.COffset(minX, syIdx)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			dRow := out[dy*rowStride : (dy+1)*rowStride]
			if sx == 1 && minX&1 == 0 {
				dx := 0
				for ; dx+1 < w; dx += 2 {
					cx := dx >> 1
					cb, cr := cbRow[cx], crRow[cx]
					r0, g0, b0 := ycbcrPixel(yRow[dx], cb, cr)
					r1, g1, b1 := ycbcrPixel(yRow[dx+1], cb, cr)
					o := dx * 3
					dRow[o], dRow[o+1], dRow[o+2] = r0, g0, b0
					dRow[o+3], dRow[o+4], dRow[o+5] = r1, g1, b1
				}
				if dx < w {
					cx := dx >> 1
					r, g, b := ycbcrPixel(yRow[dx], cbRow[cx], crRow[cx])
					o := dx * 3
					dRow[o], dRow[o+1], dRow[o+2] = r, g, b
				}
			} else {
				for dx := range w {
					cx := ((minX + dx) >> sx) - cBase
					r, g, b := ycbcrPixel(yRow[dx], cbRow[cx], crRow[cx])
					o := dx * 3
					dRow[o], dRow[o+1], dRow[o+2] = r, g, b
				}
			}
		}
	}) {
		return nil
	}
	return out
}

func nycbcraToNRGBA(ctx context.Context, src *image.NYCbCrA) []byte {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	out := make([]byte, w*h*4)
	sx, _, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		rgba := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(rgba, rgba.Bounds(), &src.YCbCr, src.Rect.Min, draw.Src)
		if ctx.Err() != nil {
			return nil
		}
		for y := range h {
			aRow := src.A[src.AOffset(src.Rect.Min.X, src.Rect.Min.Y+y):][:w]
			dRow := rgba.Pix[y*rgba.Stride:]
			for x, alpha := range aRow {
				dRow[x*4+3] = alpha
			}
		}
		return rgba.Pix
	}
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	cBase := minX >> sx
	rowStride := w * 4
	if !parallelRows(ctx, h, w*h, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			syIdx := minY + dy
			yRow := src.Y[src.YOffset(minX, syIdx):]
			aRow := src.A[src.AOffset(minX, syIdx):]
			cOff := src.COffset(minX, syIdx)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			dRow := out[dy*rowStride : (dy+1)*rowStride]
			for dx := range w {
				cx := ((minX + dx) >> sx) - cBase
				r, g, b := ycbcrPixel(yRow[dx], cbRow[cx], crRow[cx])
				o := dx * 4
				dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = r, g, b, aRow[dx]
			}
		}
	}) {
		return nil
	}
	return out
}

// Fast RFC-2083 PNG encoder using a single Sub filter and pooled zlib.Writer.
// Avoids stdlib image/png's 5-filter brute-force search and per-call zlib allocs.
var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
var pngIEND = []byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}

func writePNGFrame(ctx context.Context, w, h int, colorType byte, writeRows func(zw *zlib.Writer) error) []byte {
	var buf bytes.Buffer
	est := w * h
	if est < 4096 {
		est = 4096
	}
	buf.Grow(est + 64)
	buf.Write(pngSignature)

	// IHDR (13 bytes)
	var ihdr [25]byte
	binary.BigEndian.PutUint32(ihdr[0:4], 13)
	copy(ihdr[4:8], "IHDR")
	binary.BigEndian.PutUint32(ihdr[8:12], uint32(w))
	binary.BigEndian.PutUint32(ihdr[12:16], uint32(h))
	ihdr[16] = 8 // bit depth
	ihdr[17] = colorType
	binary.BigEndian.PutUint32(ihdr[21:25], crc32.ChecksumIEEE(ihdr[4:21]))
	buf.Write(ihdr[:])

	// IDAT placeholder
	idatLenOff := buf.Len()
	buf.Write([]byte{0, 0, 0, 0, 'I', 'D', 'A', 'T'})
	idatDataStart := buf.Len()

	zw := zlibPool.Get().(*zlib.Writer)
	zw.Reset(&buf)
	err := writeRows(zw)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	zw.Reset(io.Discard)
	zlibPool.Put(zw)
	if err != nil || ctx.Err() != nil {
		return nil
	}

	raw := buf.Bytes()
	idatLen := len(raw) - idatDataStart
	binary.BigEndian.PutUint32(raw[idatLenOff:idatLenOff+4], uint32(idatLen))
	crc := crc32.ChecksumIEEE(raw[idatLenOff+4:])
	var crcBytes [4]byte
	binary.BigEndian.PutUint32(crcBytes[:], crc)
	buf.Write(crcBytes[:])
	buf.Write(pngIEND)
	return buf.Bytes()
}

func fastEncodePNGRGB24(ctx context.Context, w, h int, rgb []byte) []byte {
	rowLen := w * 3
	line := make([]byte, 1+rowLen)
	line[0] = 1 // PNG Sub filter
	return writePNGFrame(ctx, w, h, 2, func(zw *zlib.Writer) error {
		for y := range h {
			if y&31 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			src := rgb[y*rowLen : (y+1)*rowLen]
			if rowLen >= 3 {
				line[1], line[2], line[3] = src[0], src[1], src[2]
				for i := 3; i < rowLen; i++ {
					line[1+i] = src[i] - src[i-3]
				}
			}
			if _, err := zw.Write(line); err != nil {
				return err
			}
		}
		return nil
	})
}

func fastEncodePNGRGBAOpaque(ctx context.Context, img *image.RGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	rowLen := w * 3
	line := make([]byte, 1+rowLen)
	line[0] = 1 // PNG Sub filter
	return writePNGFrame(ctx, w, h, 2, func(zw *zlib.Writer) error {
		for y := range h {
			if y&31 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			src := img.Pix[y*img.Stride : y*img.Stride+w*4]
			var pr, pg, pb byte
			dst := line[1:]
			for x := range w {
				s := x * 4
				d := x * 3
				r, g, b := src[s], src[s+1], src[s+2]
				dst[d], dst[d+1], dst[d+2] = r-pr, g-pg, b-pb
				pr, pg, pb = r, g, b
			}
			if _, err := zw.Write(line); err != nil {
				return err
			}
		}
		return nil
	})
}

func fastEncodePNGRGBAPremul(ctx context.Context, img *image.RGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	rowLen := w * 4
	line := make([]byte, 1+rowLen)
	line[0] = 1 // PNG Sub filter
	return writePNGFrame(ctx, w, h, 6, func(zw *zlib.Writer) error {
		for y := range h {
			if y&31 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			src := img.Pix[y*img.Stride : y*img.Stride+rowLen]
			var pr, pg, pb, pa byte
			dst := line[1:]
			for i := 0; i < rowLen; i += 4 {
				r, g, b, a := src[i], src[i+1], src[i+2], src[i+3]
				switch a {
				case 0:
					r, g, b = 0, 0, 0
				case 0xff:
				default:
					aa := uint32(a)
					r = uint8((uint32(r)*0xff + aa/2) / aa)
					g = uint8((uint32(g)*0xff + aa/2) / aa)
					b = uint8((uint32(b)*0xff + aa/2) / aa)
				}
				dst[i], dst[i+1], dst[i+2], dst[i+3] = r-pr, g-pg, b-pb, a-pa
				pr, pg, pb, pa = r, g, b, a
			}
			if _, err := zw.Write(line); err != nil {
				return err
			}
		}
		return nil
	})
}

func fastEncodePNGNRGBA(ctx context.Context, w, h int, pix []byte, stride int) []byte {
	rowLen := w * 4
	line := make([]byte, 1+rowLen)
	line[0] = 1 // PNG Sub filter
	return writePNGFrame(ctx, w, h, 6, func(zw *zlib.Writer) error {
		for y := range h {
			if y&31 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			src := pix[y*stride : y*stride+rowLen]
			if rowLen >= 4 {
				line[1], line[2], line[3], line[4] = src[0], src[1], src[2], src[3]
				for i := 4; i < rowLen; i++ {
					line[1+i] = src[i] - src[i-4]
				}
			}
			if _, err := zw.Write(line); err != nil {
				return err
			}
		}
		return nil
	})
}

type placement struct {
	src              *terminalImage
	id               uint32
	cell             image.Point // measured cell at the time of a raster placement
	x, y, cols, rows int
	first, total     int // visible rows of a thumbnail in the conversation
	crop             image.Rectangle
	inset            image.Point // sub-cell positioning for a 1:1 crop
	ephemeral        bool        // viewer or disappearing image: always d=I when hidden
}

const maxResidentKittyImages = 24

type terminalGraphics struct {
	out           io.Writer
	protocol      imageProtocol
	eraseBG       string
	reported      image.Point
	render        *rasterJob
	workers       sync.WaitGroup
	last, next    []placement
	upload        *transmission
	resized       bool
	keepHidden    bool // allow keeping off-screen inline thumbnails in terminal GPU cache (d=i)
	purgeNext     bool // force full d=I purge on next removeHidden (lock, delete, expire, clear)
	syncUpdate    bool // wrap real Kitty terminal frames with CSI ? 2026 h/l
	cachedCell    image.Point
	hasCell       bool
	cmdBuf        []byte
	txBuf         []byte
	resident      map[*terminalImage]uint32
	residentOrder []*terminalImage
	rasterCache   map[rasterCacheKey]*cachedRaster
	rasterOrder   []rasterCacheKey
	rasterBytes   int
}

func (g *terminalGraphics) cellSize() image.Point {
	if g.reported != (image.Point{}) {
		return g.reported
	}
	var cell image.Point
	if g.hasCell && !g.resized {
		cell = g.cachedCell
	} else {
		if tty, ok := g.out.(interface {
			WindowSize() (tcell.WindowSize, error)
		}); ok {
			if ws, err := tty.WindowSize(); err == nil && ws.Width > 0 && ws.Height > 0 {
				w, h := ws.CellDimensions()
				if w > 0 && h > 0 && w <= 128 && h <= 256 {
					cell = image.Pt(w, h)
				}
			}
		}
		g.cachedCell, g.hasCell = cell, true
	}
	if cell != (image.Point{}) {
		return cell
	}
	if g.protocol == sixelProtocol && os.Getenv("WT_SESSION") != "" {
		return image.Pt(10, 20)
	}
	if g.protocol != kittyProtocol {
		return image.Pt(8, 16)
	}
	return image.Point{}
}

func (g *terminalGraphics) row(src *terminalImage, x, y, cols, total, line int) *placement {
	if n := len(g.next); n != 0 && g.next[n-1].src == src {
		g.next[n-1].rows++
		return &g.next[n-1]
	}
	g.next = append(g.next, placement{src: src, x: x, y: y, cols: cols, rows: 1, first: line, total: total})
	return &g.next[len(g.next)-1]
}

func appendKittyDelete(buf []byte, freeData bool, id uint32) []byte {
	if freeData {
		buf = append(buf, "\x1b_Ga=d,d=I,i="...)
	} else {
		buf = append(buf, "\x1b_Ga=d,d=i,i="...)
	}
	buf = strconv.AppendUint(buf, uint64(id), 10)
	return append(buf, ",q=2\x1b\\"...)
}

func (g *terminalGraphics) storeResident(src *terminalImage, id uint32) []byte {
	if g.resident == nil {
		g.resident = make(map[*terminalImage]uint32, maxResidentKittyImages)
	}
	if _, exists := g.resident[src]; exists {
		return g.cmdBuf
	}
	for len(g.residentOrder) >= maxResidentKittyImages {
		evict := g.residentOrder[0]
		g.residentOrder = g.residentOrder[1:]
		if eid, ok := g.resident[evict]; ok {
			delete(g.resident, evict)
			g.cmdBuf = appendKittyDelete(g.cmdBuf, true, eid)
		}
	}
	g.resident[src] = id
	g.residentOrder = append(g.residentOrder, src)
	return g.cmdBuf
}

func (g *terminalGraphics) takeResident(src *terminalImage) uint32 {
	if len(g.resident) == 0 {
		return 0
	}
	id, ok := g.resident[src]
	if !ok {
		return 0
	}
	delete(g.resident, src)
	for i, item := range g.residentOrder {
		if item == src {
			g.residentOrder = append(g.residentOrder[:i], g.residentOrder[i+1:]...)
			break
		}
	}
	return id
}

func (g *terminalGraphics) purgeResident() {
	for _, src := range g.residentOrder {
		if id, ok := g.resident[src]; ok {
			g.cmdBuf = appendKittyDelete(g.cmdBuf, true, id)
		}
	}
	clear(g.resident)
	g.residentOrder = nil
	g.txBuf = nil
}

// Delete placements AND their pixel data before painting a privacy screen.
// Only touch this instance's images. A terminal sync can discard graphics
// independently of the text, so force a fresh transmission on sync.
func (g *terminalGraphics) removeHidden(sync bool) {
	if g.protocol != kittyProtocol {
		g.removeRaster(sync || g.resized)
		return
	}
	g.cmdBuf = g.cmdBuf[:0]
	keepCache := !sync && g.keepHidden && !g.purgeNext
	g.purgeNext = false
	for _, prev := range g.last {
		if prev.id == 0 {
			continue // waiting for another visible transfer to finish
		}
		keep := false
		if !sync {
			for i := range g.next {
				if g.next[i].src == prev.src {
					g.next[i].id = prev.id
					keep = true
					break
				}
			}
		}
		if !keep {
			// Removing a different row must not interrupt this transfer.
			abortedUpload := false
			if g.upload != nil && g.upload.id == prev.id {
				g.upload = nil
				abortedUpload = true
			}
			// Keep completed inline thumbnails cached in terminal GPU memory
			// during active chat scrolling and F4 zoom; purge full-res viewer
			// images, partial uploads, and everything on privacy/sync events.
			if keepCache && !prev.ephemeral && !abortedUpload {
				g.cmdBuf = appendKittyDelete(g.cmdBuf, false, prev.id)
				g.cmdBuf = g.storeResident(prev.src, prev.id)
			} else {
				g.cmdBuf = appendKittyDelete(g.cmdBuf, true, prev.id)
			}
		}
	}
	if !keepCache {
		g.purgeResident()
	}
	if len(g.cmdBuf) > 0 {
		_, _ = g.out.Write(g.cmdBuf)
		g.cmdBuf = g.cmdBuf[:0]
	}
}

func (g *terminalGraphics) findLast(id uint32) (placement, bool) {
	for _, prev := range g.last {
		if prev.id == id {
			return prev, true
		}
	}
	return placement{}, false
}

func (g *terminalGraphics) show() {
	if g.protocol != kittyProtocol {
		g.showRaster()
		return
	}
	g.cmdBuf = g.cmdBuf[:0]
	for i := range g.next {
		cur := &g.next[i]
		if cur.id == 0 {
			// Reclaim an already-uploaded inline image from Kitty's GPU cache.
			if cached := g.takeResident(cur.src); cached != 0 {
				cur.id = cached
				g.appendPlace(cur)
				continue
			}
			// Kitty chunks belonging to separate images cannot interleave.
			// Recheck the visible placements after the current upload.
			if g.upload != nil {
				continue
			}
			cur.id = rand.Uint32() | 1
			tx := &transmission{id: cur.id, terminalImage: cur.src}
			if len(tx.data) > burstBytes {
				g.upload = tx
				continue
			}
			// Flush any prior placements before writing inline transmission.
			if len(g.cmdBuf) > 0 {
				_, _ = g.out.Write(g.cmdBuf)
				g.cmdBuf = g.cmdBuf[:0]
			}
			if err := tx.writeWithBuf(g.out, len(tx.data), &g.txBuf); err != nil {
				continue
			}
		} else if (g.upload != nil && g.upload.id == cur.id) ||
			(!g.resized && samePlacement(g, cur)) {
			continue
		}
		g.appendPlace(cur)
	}
	if len(g.cmdBuf) > 0 {
		_, _ = g.out.Write(g.cmdBuf)
		g.cmdBuf = g.cmdBuf[:0]
	}
	clear(g.last)
	g.last, g.next = g.next, g.last[:0]
	g.resized = false
}

func samePlacement(g *terminalGraphics, cur *placement) bool {
	prev, ok := g.findLast(cur.id)
	return ok && prev == *cur
}

func (g *terminalGraphics) appendPlace(cur *placement) {
	crop := cur.crop
	if cur.total > 0 {
		// Scroll by replacing the placement without retransmitting the image.
		h := cur.src.size.Y
		y := cur.first * h / cur.total
		bottom := max(y+1, (cur.first+cur.rows)*h/cur.total)
		crop = image.Rect(0, y, cur.src.size.X, bottom)
	}
	cmd := g.cmdBuf
	cmd = append(cmd, "\x1b7\x1b["...)
	cmd = strconv.AppendInt(cmd, int64(cur.y+1), 10)
	cmd = append(cmd, ';')
	cmd = strconv.AppendInt(cmd, int64(cur.x+1), 10)
	cmd = append(cmd, "H\x1b_Ga=p,i="...)
	cmd = strconv.AppendUint(cmd, uint64(cur.id), 10)
	cmd = append(cmd, ",p=1,q=2,C=1,x="...)
	cmd = strconv.AppendInt(cmd, int64(crop.Min.X), 10)
	cmd = append(cmd, ",y="...)
	cmd = strconv.AppendInt(cmd, int64(crop.Min.Y), 10)
	cmd = append(cmd, ",w="...)
	cmd = strconv.AppendInt(cmd, int64(crop.Dx()), 10)
	cmd = append(cmd, ",h="...)
	cmd = strconv.AppendInt(cmd, int64(crop.Dy()), 10)
	if cur.cols > 0 && cur.rows > 0 {
		cmd = append(cmd, ",c="...)
		cmd = strconv.AppendInt(cmd, int64(cur.cols), 10)
		cmd = append(cmd, ",r="...)
		cmd = strconv.AppendInt(cmd, int64(cur.rows), 10)
	} else {
		// Omitting c,r bypasses resampling: one source pixel per screen pixel.
		cmd = append(cmd, ",X="...)
		cmd = strconv.AppendInt(cmd, int64(cur.inset.X), 10)
		cmd = append(cmd, ",Y="...)
		cmd = strconv.AppendInt(cmd, int64(cur.inset.Y), 10)
	}
	g.cmdBuf = append(cmd, "\x1b\\\x1b8"...)
}

func (g *terminalGraphics) place(cur *placement) {
	g.cmdBuf = g.cmdBuf[:0]
	g.appendPlace(cur)
	_, _ = g.out.Write(g.cmdBuf)
	g.cmdBuf = g.cmdBuf[:0]
}

// The terminal accepts at most 4096 base64 bytes per chunk. Keep a burst
// short enough for focus events, privacy and cancellation between writes.
const burstBytes = 32 * 3072

type transmission struct {
	*terminalImage
	id     uint32
	offset int
	buf    []byte
}

func (tx *transmission) write(out io.Writer, budget int) error {
	return tx.writeWithBuf(out, budget, &tx.buf)
}

func (tx *transmission) writeWithBuf(out io.Writer, budget int, scratch *[]byte) error {
	end := min(len(tx.data), tx.offset+budget)
	if tx.offset >= end {
		return nil
	}
	// Batch all chunks of this burst into a single write(2) syscall.
	chunks := (end - tx.offset + 3071) / 3072
	need := ((end-tx.offset+2)/3)*4 + chunks*48 + 64
	buf := *scratch
	if cap(buf) < need {
		buf = make([]byte, 0, need)
	} else {
		buf = buf[:0]
	}
	for tx.offset < end {
		buf = append(buf, "\x1b_G"...)
		if tx.offset == 0 {
			switch {
			case tx.rgb:
				buf = append(buf, "a=t,f=24,s="...)
				buf = strconv.AppendInt(buf, int64(tx.size.X), 10)
				buf = append(buf, ",v="...)
				buf = strconv.AppendInt(buf, int64(tx.size.Y), 10)
				buf = append(buf, ",i="...)
				buf = strconv.AppendUint(buf, uint64(tx.id), 10)
				buf = append(buf, ',')
			case tx.rgba:
				buf = append(buf, "a=t,f=32,s="...)
				buf = strconv.AppendInt(buf, int64(tx.size.X), 10)
				buf = append(buf, ",v="...)
				buf = strconv.AppendInt(buf, int64(tx.size.Y), 10)
				buf = append(buf, ",i="...)
				buf = strconv.AppendUint(buf, uint64(tx.id), 10)
				buf = append(buf, ',')
			default:
				buf = append(buf, "a=t,f=100,i="...)
				buf = strconv.AppendUint(buf, uint64(tx.id), 10)
				buf = append(buf, ',')
			}
		}
		next := min(len(tx.data), tx.offset+3072)
		if next < len(tx.data) {
			buf = append(buf, "q=2,m=1;"...)
		} else {
			buf = append(buf, "q=2,m=0;"...)
		}
		buf = base64.StdEncoding.AppendEncode(buf, tx.data[tx.offset:next])
		buf = append(buf, '\x1b', '\\')
		tx.offset = next
	}
	*scratch = buf
	n, err := out.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

func (g *terminalGraphics) advance() error {
	return g.advanceBudget(burstBytes)
}

func (g *terminalGraphics) advanceBatch() error {
	budget := burstBytes
	if !isRemoteTTY() {
		// On a local terminal PTY, writing 384 KiB (~512 KiB base64) in one
		// syscall takes <1 ms while slashing event-loop ticks and syscalls 4x.
		budget = 4 * burstBytes
	}
	return g.advanceBudget(budget)
}

func (g *terminalGraphics) advanceBudget(budget int) error {
	tx := g.upload
	if err := tx.writeWithBuf(g.out, budget, &g.txBuf); err != nil {
		return err
	}
	if tx.offset == len(tx.data) {
		g.upload = nil
		// The user may have scrolled during the upload. Use the latest
		// crop of this image, which can be anywhere in the visible frame.
		for i := range g.last {
			if g.last[i].id == tx.id {
				g.place(&g.last[i])
				break
			}
		}
	}
	return nil
}
