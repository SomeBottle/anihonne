package main

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"

	"golang.org/x/image/draw"
)

// prepareModelImage 把原图缩放到短边不超过 shortSide，并以指定质量重新编码为 JPEG
// data 是原始图像字节，支持 JPEG、PNG 和 GIF
// shortSide 是送入模型图像的短边像素上限，不会放大小图
// quality 是 JPEG 压缩质量，范围为 1 到 100
func prepareModelImage(data []byte, shortSide, quality int) ([]byte, error) {
	if shortSide < 1 {
		return nil, fmt.Errorf("图像短边上限必须大于 0")
	}
	if quality < 1 || quality > 100 {
		return nil, fmt.Errorf("JPEG 质量必须在 1 到 100 之间")
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("解码图像: %w", err)
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width < 1 || height < 1 {
		return nil, fmt.Errorf("图像尺寸无效: %dx%d", width, height)
	}

	newWidth, newHeight := width, height
	if width <= height && width > shortSide {
		newWidth = shortSide
		newHeight = max(1, int(math.Round(float64(height)*float64(newWidth)/float64(width))))
	} else if height < width && height > shortSide {
		newHeight = shortSide
		newWidth = max(1, int(math.Round(float64(width)*float64(newHeight)/float64(height))))
	}
	target := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))
	if newWidth == width && newHeight == height {
		draw.Draw(target, target.Bounds(), source, bounds.Min, draw.Src)
	} else {
		draw.CatmullRom.Scale(target, target.Bounds(), source, bounds, draw.Src, nil)
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, target, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("编码 JPEG 图像: %w", err)
	}
	return encoded.Bytes(), nil
}

// completeJPEG 快速检查响应是否为有首尾标记且非空的完整 JPEG
// data 是待检查的图片字节，用于在昂贵的解码前拒绝明显的错误响应
func completeJPEG(data []byte) bool {
	return len(data) >= 100 && data[0] == 0xff && data[1] == 0xd8 &&
		data[len(data)-2] == 0xff && data[len(data)-1] == 0xd9
}
