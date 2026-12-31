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

// Report only coarse capabilities of the installed runtime, never the GPU
// device, driver version or Chrome command line. The hardware assertion is
// opt-in so an ordinary offline CI run can still verify software rendering.
func TestGraphicsBackend(t *testing.T) {
	s := fixtureSession(t)
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool]("(()=>{"+drawPixel+";return drawPixel('webgl')&&drawPixel('webgl2')})()"))
	if err != nil || !ok {
		t.Fatalf("WebGL readback failed: %v", err)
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
	if os.Getenv("CHROMLER_TEST_REQUIRE_GPU") == "1" && (s.graphicsRequest != "vulkan" || !vulkan || software || !enabled) {
		t.Fatal("hardware Vulkan rendering could not be confirmed")
	}
}
