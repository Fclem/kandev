package orchestrator

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
)

// The loopback peer runs no commands: it supplies fixed platform responses and
// connects Docker stdio and the agentctl forward to their HTTP fixtures.
func retainedDockerSSHMetadata(t *testing.T, engine, control string) map[string]interface{} {
	t.Helper()
	clientKey := retainedDockerSSHKey(t)
	hostKey, err := ssh.NewSignerFromKey(retainedDockerSSHKey(t))
	require.NoError(t, err)
	publicKey, err := ssh.NewPublicKey(clientKey.Public())
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(publicKey.Marshal(), offered.Marshal()) {
			return nil, errors.New("unexpected fixture client key")
		}
		return nil, nil
	}}
	cfg.AddHostKey(hostKey)
	key, err := ssh.MarshalPrivateKey(clientKey, "")
	require.NoError(t, err)
	identityFile := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(identityFile, pem.EncodeToMemory(key), 0o600))

	var listen net.ListenConfig
	listener, err := listen.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serveRetainedDockerSSH(t.Context(), conn, cfg, engine, control)
		}
	}()
	return map[string]interface{}{
		lifecycle.MetadataKeySSHHost: "127.0.0.1", lifecycle.MetadataKeySSHUser: "fixture",
		lifecycle.MetadataKeySSHPort:            strconv.Itoa(listener.Addr().(*net.TCPAddr).Port),
		lifecycle.MetadataKeySSHHostFingerprint: ssh.FingerprintSHA256(hostKey.PublicKey()),
		lifecycle.MetadataKeySSHIdentitySource:  "file", lifecycle.MetadataKeySSHIdentityFile: identityFile,
	}
}

func retainedDockerSSHKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return key
}

func serveRetainedDockerSSH(ctx context.Context, conn net.Conn, cfg *ssh.ServerConfig, engine, control string) {
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	var workers sync.WaitGroup
	workers.Go(func() { ssh.DiscardRequests(requests) })
	for incoming := range channels {
		workers.Go(func() { serveRetainedDockerChannel(ctx, incoming, engine, control) })
	}
	workers.Wait()
}

func serveRetainedDockerChannel(ctx context.Context, incoming ssh.NewChannel, engine, control string) {
	switch incoming.ChannelType() {
	case "session":
		channel, requests, err := incoming.Accept()
		if err == nil {
			defer func() { _ = channel.Close() }()
			serveRetainedDockerCommand(ctx, channel, requests, engine)
		}
	case "direct-tcpip":
		var forward struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		err := ssh.Unmarshal(incoming.ExtraData(), &forward)
		_, port, _ := net.SplitHostPort(control)
		if err != nil || forward.Host != "127.0.0.1" || strconv.FormatUint(uint64(forward.Port), 10) != port {
			_ = incoming.Reject(ssh.Prohibited, "unexpected forward")
			return
		}
		channel, requests, err := incoming.Accept()
		if err == nil {
			defer func() { _ = channel.Close() }()
			go ssh.DiscardRequests(requests)
			_ = relayRetainedDockerSSH(ctx, channel, control)
		}
	default:
		_ = incoming.Reject(ssh.UnknownChannelType, incoming.ChannelType())
	}
}

func serveRetainedDockerCommand(ctx context.Context, channel ssh.Channel, requests <-chan *ssh.Request, engine string) {
	outputs := map[string]string{"uname -a": "Linux fixture", "uname -s": "Linux", "uname -m": "x86_64", "git --version": "git version 2.45.0"}
	for req := range requests {
		var exec struct{ Command string }
		if req.Type != "exec" || ssh.Unmarshal(req.Payload, &exec) != nil {
			_ = req.Reply(false, nil)
			continue
		}
		output, platform := outputs[exec.Command]
		engineCommand := exec.Command == "docker system dial-stdio"
		_ = req.Reply(platform || engineCommand, nil)
		if !platform && !engineCommand {
			return
		}
		var status uint32
		if engineCommand {
			if err := relayRetainedDockerSSH(ctx, channel, engine); err != nil {
				status = 1
			}
		} else {
			_, _ = io.WriteString(channel, output+"\n")
		}
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		return
	}
}

func relayRetainedDockerSSH(ctx context.Context, channel ssh.Channel, addr string) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(conn, channel)
		_ = conn.(*net.TCPConn).CloseWrite()
	}()
	_, err = io.Copy(channel, conn)
	_ = channel.CloseWrite()
	<-done
	return err
}
