package driver

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"k8s.io/klog/v2"

	"github.com/Ruakij/union-csi-driver/internal/endpoint"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
)

// nonBlockingGRPCServer serves the Identity and Node services on a goroutine.
type nonBlockingGRPCServer struct {
	server  *grpc.Server
	cleanup func()
}

func newNonBlockingGRPCServer() *nonBlockingGRPCServer {
	return &nonBlockingGRPCServer{}
}

func (s *nonBlockingGRPCServer) Start(ep string, ids csi.IdentityServer, ns csi.NodeServer) {
	serve := s.listen(ep, ids, ns)
	go serve()
}

func (s *nonBlockingGRPCServer) Stop() {
	s.server.GracefulStop()
	s.cleanup()
}

func (s *nonBlockingGRPCServer) ForceStop() {
	s.server.Stop()
	s.cleanup()
}

// listen sets the server up, so that it can be stopped from then on, and returns
// the call that serves it.
func (s *nonBlockingGRPCServer) listen(ep string, ids csi.IdentityServer, ns csi.NodeServer) func() {
	listener, cleanup, err := endpoint.Listen(ep)
	if err != nil {
		klog.Fatalf("Failed to listen: %v", err)
	}

	opts := []grpc.ServerOption{
		grpc.UnaryInterceptor(logGRPC),
	}
	server := grpc.NewServer(opts...)
	s.server = server
	s.cleanup = cleanup

	csi.RegisterIdentityServer(server, ids)
	csi.RegisterNodeServer(server, ns)

	klog.Infof("Listening for connections on address: %#v", listener.Addr())

	return func() {
		// ErrServerStopped means Stop came first.
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			klog.Fatalf("Failed to serve: %v", err)
		}
	}
}

func logGRPC(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	pri := klog.Level(3)
	if info.FullMethod == "/csi.v1.Identity/Probe" {
		pri = 5
	}
	klog.V(pri).Infof("GRPC call: %s", info.FullMethod)

	v5 := klog.V(5)
	if v5.Enabled() {
		v5.Infof("GRPC request: %s", protosanitizer.StripSecrets(req))
	}
	resp, err := handler(ctx, req)
	if err != nil {
		klog.Errorf("GRPC error: %v", err)
	}
	if v5.Enabled() {
		v5.Infof("GRPC response: %s", protosanitizer.StripSecrets(resp))
	}

	return resp, err
}
