package qr_share

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"math/rand"
	"testing"

	"github.com/makiuchi-d/gozxing"
	qrreader "github.com/makiuchi-d/gozxing/qrcode"
	qrcode "github.com/skip2/go-qrcode"
)

func TestProbeQRDecodeStability(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	levels := []qrcode.RecoveryLevel{qrcode.Low, qrcode.Medium, qrcode.High, qrcode.Highest}
	failures := make([]int, len(levels))
	for index := 0; index < 200; index++ {
		id := make([]byte, 24)
		if _, err := random.Read(id); err != nil {
			t.Fatal(err)
		}
		content := "http://127.0.0.1:12345/s/" + base64.RawURLEncoding.EncodeToString(id)
		for levelIndex, level := range levels {
			data, err := qrcode.Encode(content, level, 256)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			bounds := img.Bounds()
			pixels := make([]int, bounds.Dx()*bounds.Dy())
			for y := 0; y < bounds.Dy(); y++ {
				for x := 0; x < bounds.Dx(); x++ {
					r, g, b, _ := img.At(x+bounds.Min.X, y+bounds.Min.Y).RGBA()
					pixels[y*bounds.Dx()+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
				}
			}
			bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewRGBLuminanceSource(bounds.Dx(), bounds.Dy(), pixels)))
			if err != nil {
				failures[levelIndex]++
				continue
			}
			decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
			if err != nil || decoded.GetText() != content {
				failures[levelIndex]++
				if failures[levelIndex] <= 3 {
					t.Logf("level=%d payload=%s error=%v", level, content, err)
				}
			}
		}
	}
	t.Logf("decode failures by level (Low, Medium, High, Highest): %v", failures)
}
