package uploads

import "testing"

// The worked example in Cloudinary's signature documentation.
func TestSignaturesMatchCloudinarysExample(t *testing.T) {
	c := NewCloudinary("demo", "key", "abcd", "https://api.cloudinary.com")
	got := c.sign(map[string]string{
		"timestamp": "1315060510",
		"public_id": "sample_image",
		"eager":     "w_400,h_300,c_pad|w_260,h_200,c_crop",
	})
	if got != "bfd09f95f331f558cbd1320e67aa8d488770583e" {
		t.Fatalf("signature %s", got)
	}
}

func TestUploadAddresses(t *testing.T) {
	c := NewCloudinary("demo", "key", "secret", "https://api.cloudinary.com/")
	if got := c.uploadURL("video"); got != "https://api.cloudinary.com/v1_1/demo/video/upload" {
		t.Fatalf("upload url %s", got)
	}
	if (&Cloudinary{}).Configured() || NewCloudinary("demo", "", "secret", "").Configured() {
		t.Fatal("an incomplete Cloudinary setup counts as configured")
	}
}
