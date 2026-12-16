package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/jpeg"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"golang.org/x/image/draw"
)

var _ model.ImageSender = (*Service)(nil)

type imageTransport interface {
	SendImage(ctx context.Context, m model.Message, quoted *model.Message, expiration uint32,
		upload model.ImageUpload) (int64, error)
}

func (s *Service) SendImage(ctx context.Context, r model.SendRequest, data []byte) (model.Message, error) {
	if len(data) == 0 || len(data) > model.MaxImageBytes {
		return model.Message{}, model.ErrInvalid
	}
	return s.send(ctx, r, data)
}

// Bound allocations before decoding, and reserve a thumbnail so even a
// pending send can be displayed without downloading it from WhatsApp.
func prepareUpload(m *model.Message, data []byte) (model.ImageUpload, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > model.MaxSendImageSide ||
		cfg.Height > model.MaxSendImageSide || cfg.Width*cfg.Height > model.MaxImagePixels {
		return model.ImageUpload{}, model.ErrInvalid
	}
	src, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil || src.Bounds().Size() != image.Pt(cfg.Width, cfg.Height) {
		return model.ImageUpload{}, model.ErrInvalid
	}
	const side = 192
	if longest := max(cfg.Width, cfg.Height); longest > side {
		w, h := max(1, cfg.Width*side/longest), max(1, cfg.Height*side/longest)
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
		src = dst
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, src, &jpeg.Options{Quality: 80}) != nil || buf.Len() > model.MaxThumbnailBytes {
		return model.ImageUpload{}, model.ErrInvalid
	}
	sum := sha256.Sum256(data)
	upload := model.ImageUpload{JPEG: data, Width: uint32(cfg.Width), Height: uint32(cfg.Height)}
	if strings.TrimSpace(m.Text) != "" {
		upload.Caption = m.Text
	}
	m.Media = &model.Media{Thumbnail: buf.Bytes(), UploadSHA256: &sum}
	m.Kind, m.Text = "image", "[Imagen]"
	if upload.Caption != "" {
		m.Text += " " + upload.Caption
	}
	return upload, nil
}

func (s *Service) dispatchImage(ctx context.Context, tx imageTransport, m model.Message, reply *model.Message, ttl uint32, upload model.ImageUpload) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	upload.SaveReference = func(ctx context.Context, ref []byte) error {
		if err := s.requireLinked(ctx); err != nil {
			return model.ErrOffline
		}
		if err := s.index.SaveUpload(ctx, m, reply, ref); err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return model.ErrNotFound
			}
			return model.ErrUpload
		}
		return nil
	}
	return tx.SendImage(ctx, m, reply, ttl, upload)
}
