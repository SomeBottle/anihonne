package main

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

// decodeTestImage 解码 prepareModelImage 返回的 JPEG 并返回其像素尺寸
// t 是当前测试
// data 是编码后的 JPEG 字节
func decodeTestImage(t *testing.T, data []byte) (int, int, string) {
	t.Helper()
	decoded, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("解码预处理后的图像: %v", err)
	}
	bounds := decoded.Bounds()
	return bounds.Dx(), bounds.Dy(), format
}

// TestPrepareModelImageResizesShortSide 验证横图和竖图都按短边上限等比缩小，并始终输出 JPEG
func TestPrepareModelImageResizesShortSide(t *testing.T) {
	cases := []struct {
		name             string
		width, height    int
		shortSide        int
		wantWidth, wantH int
	}{
		{"横图缩放到短边 48", 200, 100, 48, 96, 48},
		{"竖图缩放到短边 40", 80, 160, 40, 40, 80},
		{"小图不放大", 30, 20, 480, 30, 20},
		{"正方形缩放到边长", 100, 100, 64, 64, 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := makeTestJPEG(t, tc.width, tc.height, 120)
			processed, err := prepareModelImage(source, tc.shortSide, 75)
			if err != nil {
				t.Fatalf("prepareModelImage: %v", err)
			}
			width, height, format := decodeTestImage(t, processed)
			if format != "jpeg" || width != tc.wantWidth || height != tc.wantH {
				t.Fatalf("处理结果 = %s %dx%d，期望 jpeg %dx%d", format, width, height, tc.wantWidth, tc.wantH)
			}
		})
	}
}

// TestPrepareModelImageRejectsInvalidInput 验证坏图像、零尺寸上限和越界质量都会返回错误
func TestPrepareModelImageRejectsInvalidInput(t *testing.T) {
	valid := makeTestJPEG(t, 32, 32, 10)
	if _, err := prepareModelImage([]byte("not an image"), 48, 80); err == nil {
		t.Fatal("非图像数据应报错")
	}
	if _, err := prepareModelImage(valid, 0, 80); err == nil {
		t.Fatal("短边上限为 0 应报错")
	}
	if _, err := prepareModelImage(valid, 48, 101); err == nil {
		t.Fatal("JPEG 质量越界应报错")
	}
}

// TestCompleteJPEG 验证快速 JPEG 首尾标记检查会拒绝截断数据和错误数据
func TestCompleteJPEG(t *testing.T) {
	valid := makeTestJPEG(t, 16, 16, 20)
	if !completeJPEG(valid) {
		t.Fatal("完整 JPEG 应通过快速检查")
	}
	if completeJPEG(valid[:len(valid)-1]) {
		t.Fatal("截断末尾的 JPEG 不应通过")
	}
	if completeJPEG([]byte{0xff, 0xd8, 0xff, 0xd9}) {
		t.Fatal("过短的数据不应通过")
	}
	// 确认测试生成的确实是标准 JPEG
	if _, err := jpeg.Decode(bytes.NewReader(valid)); err != nil {
		t.Fatalf("测试辅助 JPEG 无效: %v", err)
	}
}
