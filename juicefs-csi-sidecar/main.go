package main

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
)

const (
	driverName       = "csi.juicefs.com"
	driverVersion    = "0.2.0"
	defaultMountRoot = "/run/csi/mount-root"
)

type sidecarServer struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedNodeServer

	juicefsBin string
	nodeID     string
	mu         sync.Mutex
}

func (s *sidecarServer) GetPluginInfo(ctx context.Context, req *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{
		Name:          driverName,
		VendorVersion: driverVersion,
	}, nil
}

func (s *sidecarServer) GetPluginCapabilities(ctx context.Context, req *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (s *sidecarServer) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (s *sidecarServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId: s.nodeID,
	}, nil
}

func (s *sidecarServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

func isMounted(target string) bool {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return false
	}
	defer f.Close()
	cleanTarget := filepath.Clean(target)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && filepath.Clean(fields[1]) == cleanTarget {
			return true
		}
	}
	return false
}

func (s *sidecarServer) ensureFormatted(ctx context.Context, secrets map[string]string) error {
	metaURL := strings.TrimSpace(secrets["metaurl"])
	if metaURL == "" {
		return fmt.Errorf("secret missing required key 'metaurl'")
	}
	checkCmd := exec.CommandContext(ctx, s.juicefsBin, "status", "--quiet", metaURL)
	if err := checkCmd.Run(); err == nil {
		return nil
	}

	name := strings.TrimSpace(secrets["name"])
	if name == "" {
		name = "sandbox-jfs"
	}
	args := []string{"format"}
	if v := strings.TrimSpace(secrets["storage"]); v != "" {
		args = append(args, "--storage="+v)
	}
	if v := strings.TrimSpace(secrets["bucket"]); v != "" {
		args = append(args, "--bucket="+v)
	}
	if v := strings.TrimSpace(secrets["access-key"]); v != "" {
		args = append(args, "--access-key="+v)
	}
	if v := strings.TrimSpace(secrets["secret-key"]); v != "" {
		args = append(args, "--secret-key="+v)
	}
	args = append(args, metaURL, name)

	log.Printf("[format] formatting JuiceFS volume %q", name)
	out, err := exec.CommandContext(ctx, s.juicefsBin, args...).CombinedOutput()
	if err != nil {
		if exec.CommandContext(ctx, s.juicefsBin, "status", "--quiet", metaURL).Run() == nil {
			return nil
		}
		return fmt.Errorf("juicefs format failed: %v, output: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *sidecarServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetPath := strings.TrimSpace(req.GetTargetPath())
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}

	if isMounted(targetPath) {
		log.Printf("[publish] targetPath=%s already mounted, skipping", targetPath)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	secrets := req.GetSecrets()
	metaURL := strings.TrimSpace(secrets["metaurl"])
	if metaURL == "" {
		return nil, status.Error(codes.InvalidArgument, "secrets.metaurl is required")
	}

	if err := s.ensureFormatted(ctx, secrets); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	if err := os.MkdirAll(targetPath, 0o755); err != nil {
		return nil, status.Errorf(codes.Internal, "mkdir %s failed: %v", targetPath, err)
	}

	args := []string{"mount", "-d", "--no-usage-report"}

	subPath := strings.TrimSpace(req.GetVolumeContext()["path"])
	subPath = strings.TrimLeft(subPath, "/")
	if subPath != "" && subPath != "." {
		args = append(args, "--subdir="+subPath)
	}

	if req.GetReadonly() {
		args = append(args, "--read-only")
	}

	if capMount := req.GetVolumeCapability().GetMount(); capMount != nil {
		for _, opt := range capMount.GetMountFlags() {
			opt = strings.TrimSpace(opt)
			if opt == "" {
				continue
			}
			if strings.HasPrefix(opt, "-") {
				args = append(args, opt)
			} else {
				args = append(args, "--"+opt)
			}
		}
	}

	args = append(args, "--cache-dir=/tmp/jfs-cache")
	args = append(args, metaURL, targetPath)

	log.Printf("[publish] mounting JuiceFS subdir=%q target=%s readonly=%v", subPath, targetPath, req.GetReadonly())
	cmd := exec.CommandContext(ctx, s.juicefsBin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "juicefs mount failed: %v, output: %s", err, strings.TrimSpace(string(out)))
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if isMounted(targetPath) {
			log.Printf("[publish] mounted successfully: target=%s subdir=%q", targetPath, subPath)
			return &csi.NodePublishVolumeResponse{}, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil, status.Errorf(codes.Internal, "timed out waiting for %s to appear in /proc/mounts", targetPath)
}

func (s *sidecarServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetPath := strings.TrimSpace(req.GetTargetPath())
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}
	if !isMounted(targetPath) {
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}

	log.Printf("[unpublish] unmounting target=%s", targetPath)
	out, err := exec.CommandContext(ctx, s.juicefsBin, "umount", targetPath).CombinedOutput()
	if err != nil {
		log.Printf("[unpublish] juicefs umount failed (%v: %s), trying umount -l", err, strings.TrimSpace(string(out)))
		_ = exec.CommandContext(ctx, "umount", "-l", targetPath).Run()
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// ---------------------------------------------------------------------------
// OpenKruise sandbox-runtime-storage CLI mode (`mount` / `unmount`)
// Invoked by sandbox-manager inside the business container:
//   /mnt/envd/sandbox-runtime-storage mount --driver <driver> --config <b64>
//   /mnt/envd/sandbox-runtime-storage unmount --driver <driver> --target-path <path>
// ---------------------------------------------------------------------------

func stagingPathFor(driver, originTarget string) string {
	sum := md5.Sum([]byte(filepath.Clean(originTarget)))
	return filepath.Join(defaultMountRoot, driver, hex.EncodeToString(sum[:]))
}

func dialCSI(sockPath string) (*grpc.ClientConn, error) {
	return grpc.NewClient(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
}

func createIdempotentSymlink(target, linkPath string) error {
	linkPath = filepath.Clean(linkPath)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return err
	}
	fi, err := os.Lstat(linkPath)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			existing, rerr := os.Readlink(linkPath)
			if rerr == nil && filepath.Clean(existing) == filepath.Clean(target) {
				return nil
			}
			if err := os.Remove(linkPath); err != nil {
				return err
			}
		} else if fi.IsDir() {
			entries, rerr := os.ReadDir(linkPath)
			if rerr != nil {
				return rerr
			}
			if len(entries) > 0 {
				return fmt.Errorf("target path %s is a non-empty directory", linkPath)
			}
			if err := os.Remove(linkPath); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("target path %s exists and is not an empty directory or symlink", linkPath)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, linkPath)
}

func runMountCLI(args []string) error {
	fs := flag.NewFlagSet("mount", flag.ContinueOnError)
	driver := fs.String("driver", driverName, "CSI driver name")
	cfgB64 := fs.String("config", "", "base64-encoded csi.NodePublishVolumeRequest protobuf")
	dryRun := fs.Bool("dry-run", false, "decode and validate config without invoking CSI mount")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgB64 == "" {
		return fmt.Errorf("--config is required")
	}

	raw, err := base64.StdEncoding.DecodeString(*cfgB64)
	if err != nil {
		return fmt.Errorf("base64 decode --config failed: %w", err)
	}
	csiReq := &csi.NodePublishVolumeRequest{}
	if err := proto.Unmarshal(raw, protoadapt.MessageV2Of(csiReq)); err != nil {
		return fmt.Errorf("protobuf unmarshal NodePublishVolumeRequest failed: %w", err)
	}

	originTarget := filepath.Clean(csiReq.GetTargetPath())
	if originTarget == "" || originTarget == "." {
		return fmt.Errorf("empty target_path in NodePublishVolumeRequest")
	}
	staging := stagingPathFor(*driver, originTarget)

	if *dryRun {
		fmt.Printf("DRY_RUN OK driver=%s volume_id=%s origin=%s staging=%s subdir=%q readonly=%v secrets_keys=%d\n",
			*driver, csiReq.GetVolumeId(), originTarget, staging,
			csiReq.GetVolumeContext()["path"], csiReq.GetReadonly(), len(csiReq.GetSecrets()))
		return nil
	}

	csiReq.TargetPath = staging
	if podUID := os.Getenv("POD_UID"); podUID != "" {
		if csiReq.VolumeContext == nil {
			csiReq.VolumeContext = map[string]string{}
		}
		csiReq.VolumeContext["csi.storage.k8s.io/pod.uid"] = podUID
	}

	sockPath := fmt.Sprintf("/var/run/csi/sockets/%s/csi.sock", *driver)
	conn, err := dialCSI(sockPath)
	if err != nil {
		return fmt.Errorf("dial CSI socket %s failed: %w", sockPath, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	client := csi.NewNodeClient(conn)
	if _, err := client.NodePublishVolume(ctx, csiReq); err != nil {
		return fmt.Errorf("CSI NodePublishVolume failed: %w", err)
	}
	if err := createIdempotentSymlink(staging, originTarget); err != nil {
		return fmt.Errorf("create symlink %s -> %s failed: %w", originTarget, staging, err)
	}
	fmt.Printf("mounted %s -> %s (driver=%s)\n", originTarget, staging, *driver)
	return nil
}

func runUnmountCLI(args []string) error {
	fs := flag.NewFlagSet("unmount", flag.ContinueOnError)
	driver := fs.String("driver", driverName, "CSI driver name")
	target := fs.String("target-path", "", "target path in container")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return fmt.Errorf("--target-path is required")
	}
	originTarget := filepath.Clean(*target)
	staging := stagingPathFor(*driver, originTarget)

	sockPath := fmt.Sprintf("/var/run/csi/sockets/%s/csi.sock", *driver)
	conn, err := dialCSI(sockPath)
	if err != nil {
		return fmt.Errorf("dial CSI socket %s failed: %w", sockPath, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := csi.NewNodeClient(conn)
	if _, err := client.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{TargetPath: staging}); err != nil {
		return fmt.Errorf("CSI NodeUnpublishVolume failed: %w", err)
	}
	_ = os.Remove(originTarget)
	_ = os.Remove(staging)
	return nil
}

func copySelfTo(dst string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	srcF, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer srcF.Close()

	tmp := dst + ".tmp"
	dstF, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dstF, srcF); err != nil {
		dstF.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dstF.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mount":
			if err := runMountCLI(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "mount error: %v\n", err)
				os.Exit(1)
			}
			return
		case "unmount":
			if err := runUnmountCLI(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "unmount error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	sockPath := os.Getenv("CSI_ENDPOINT")
	if sockPath == "" {
		sockPath = "/var/run/csi/sockets/csi.juicefs.com/csi.sock"
	}
	sockPath = strings.TrimPrefix(sockPath, "unix://")

	juicefsBin := os.Getenv("JUICEFS_BIN")
	if juicefsBin == "" {
		if _, err := os.Stat("/usr/local/bin/juicefs"); err == nil {
			juicefsBin = "/usr/local/bin/juicefs"
		} else {
			juicefsBin = "juicefs"
		}
	}

	sockDir := filepath.Dir(sockPath)
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		log.Fatalf("mkdir socket dir failed: %v", err)
	}
	// Expose our own static binary into the shared socket dir so the business container can
	// symlink /mnt/envd/sandbox-runtime-storage -> /var/run/csi/sockets/csi.juicefs.com/sandbox-runtime-storage
	cliDst := filepath.Join(sockDir, "sandbox-runtime-storage")
	if err := copySelfTo(cliDst); err != nil {
		log.Printf("warning: failed to publish sandbox-runtime-storage CLI to %s: %v", cliDst, err)
	} else {
		log.Printf("published sandbox-runtime-storage CLI to %s", cliDst)
	}

	_ = os.Remove(sockPath)
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		log.Fatalf("failed to listen on %s: %v", sockPath, err)
	}
	_ = os.Chmod(sockPath, 0o666)

	hostname, _ := os.Hostname()
	srv := grpc.NewServer()
	impl := &sidecarServer{
		juicefsBin: juicefsBin,
		nodeID:     hostname,
	}
	csi.RegisterIdentityServer(srv, impl)
	csi.RegisterNodeServer(srv, impl)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("received signal %v, shutting down", sig)
		srv.GracefulStop()
		_ = os.Remove(sockPath)
	}()

	log.Printf("juicefs-csi-sidecar %s listening on unix://%s (bin=%s)", driverVersion, sockPath, juicefsBin)
	if err := srv.Serve(lis); err != nil {
		log.Fatalf("grpc serve failed: %v", err)
	}
}
