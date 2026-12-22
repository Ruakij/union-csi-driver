package driver

import (
	"bytes"
	"context"
	"flag"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"k8s.io/klog/v2"
)

// A signal can stop the driver right after the start.
func TestServerStopRightAfterStart(t *testing.T) {
	s := newNonBlockingGRPCServer()
	s.Start("unix://"+t.TempDir()+"/csi.sock", csi.UnimplementedIdentityServer{}, csi.UnimplementedNodeServer{})
	s.Stop()
}

func TestLogGRPCKeepsSecretsOut(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	flags := flag.NewFlagSet("klog", flag.PanicOnError)
	klog.InitFlags(flags)
	for name, value := range map[string]string{"v": "5", "logtostderr": "false"} {
		if err := flags.Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	klog.SetOutput(&buf)

	req := &csi.NodePublishVolumeRequest{Secrets: map[string]string{"k": "hunter2"}}
	_, err := logGRPC(context.Background(), req, &grpc.UnaryServerInfo{FullMethod: "/csi.v1.Node/NodePublishVolume"},
		func(context.Context, any) (any, error) { return &csi.NodePublishVolumeResponse{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	klog.Flush()
	if !strings.Contains(buf.String(), "GRPC request") {
		t.Fatalf("request was not logged: %q", buf.String())
	}
	if strings.Contains(buf.String(), "hunter2") {
		t.Errorf("secret logged: %s", buf.String())
	}
}
