package browser

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/systeminfo"
	"github.com/chromedp/chromedp"
)

func TestGraphicsOptions(t *testing.T) {
	// Test the file and permission checks without requiring a GPU on CI.
	if renderDeviceAvailable(t.TempDir()) || renderDeviceAvailable("/no-such-render-node") || !renderDeviceAvailable("/dev/null") {
		t.Fatal("expected an accessible character device")
	}
	for _, tc := range []struct {
		software, device bool
		want             string
		flags            int
	}{
		{false, false, "auto", 0}, {false, true, "vulkan", 2},
		{true, false, "swiftshader", 2}, {true, true, "swiftshader", 2},
	} {
		mode, flags := graphicsOptions(tc.software, tc.device)
		if mode != tc.want || len(flags) != tc.flags {
			t.Fatalf("unexpected renderer selection %v: %s (%d flags)", tc, mode, len(flags))
		}
	}
}

func TestCheckGraphics(t *testing.T) {
	canvas := observation{CanvasOnly: true}
	gl := observation{WebGL: true, WebGL2: true}
	for _, tc := range []struct {
		mode           string
		native, actual observation
		want           bool
	}{
		{"auto", canvas, canvas, true},
		{"auto", observation{}, observation{}, false},
		{"auto", canvas, observation{}, false},
		{"auto", gl, canvas, false},
		{"auto", canvas, gl, false},
		{"auto", gl, observation{WebGL: true}, false},
		{"auto", observation{WebGL2: true}, observation{WebGL2: true}, false},
		{"auto", gl, observation{WebGL: true, WebGL2: true, WebGLFailed: true}, false},
		{"auto", observation{WebGL: true}, observation{WebGL: true}, true},
		{"vulkan", canvas, canvas, false},
		{"swiftshader", canvas, canvas, false},
		{"vulkan", gl, gl, true},
		{"swiftshader", gl, gl, true},
	} {
		if err := checkGraphics(tc.mode, tc.native, tc.actual); (err == nil) != tc.want {
			t.Errorf("graphics check returned %v for %+v", err, tc)
		}
	}
}

// Report only coarse capabilities of the installed runtime, never the GPU
// device, driver version or Chrome command line. The hardware assertion is
// opt-in so an ordinary offline CI run can still verify software rendering.
func TestGraphicsBackend(t *testing.T) {
	s := fixtureSession(t)
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	graphics, err := chromedp.Run(ctx, chromedp.Evaluate[observation]("(()=>{"+graphicsProbe+";return readGraphics()})()"))
	if err != nil {
		t.Fatal(err)
	}
	requireGPU := os.Getenv("CHROMLER_TEST_REQUIRE_GPU") == "1"
	if !requireGPU && s.graphicsRequest == "auto" && graphics.CanvasOnly {
		t.Log("request=auto WebGL unavailable, 2D canvas readback passed")
		return
	}
	if !graphics.WebGL || !graphics.WebGL2 {
		t.Fatal("WebGL readback failed")
	}
	info, err := cdp.Call(ctx, s.browser, systeminfo.GetInfo, cdp.Empty{})
	if err != nil || info.GPU == nil {
		t.Fatalf("missing Chromium graphics status: %v", err)
	}
	var aux struct{ GLRenderer string }
	var status struct{ WebGL string }
	if json.Unmarshal(info.GPU.AuxAttributes, &aux) != nil || json.Unmarshal(info.GPU.FeatureStatus, &status) != nil {
		t.Fatal("invalid Chromium graphics status")
	}
	renderer := strings.ToLower(aux.GLRenderer)
	software := strings.Contains(renderer, "swiftshader") || strings.Contains(renderer, "llvmpipe") || strings.Contains(renderer, "softpipe") || strings.Contains(renderer, "software")
	enabled := status.WebGL == "enabled" || status.WebGL == "enabled_on"
	vulkan := strings.Contains(renderer, "vulkan")
	t.Logf("request=%s WebGL1+2=pass Vulkan=%t softwareRenderer=%t WebGLFeatureEnabled=%t", s.Runtime()["graphicsRequest"], vulkan, software, enabled)
	if requireGPU && (s.graphicsRequest != "vulkan" || !vulkan || software || !enabled) {
		t.Fatal("hardware Vulkan rendering could not be confirmed")
	}
}
