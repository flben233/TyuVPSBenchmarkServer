package test

import (
	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/webssh/model"
	"VPSBenchmarkBackend/internal/webssh/service"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestWebSSHSessionRelaysInputAndCloses(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.Load(configPath); err != nil {
		t.Fatal(err)
	}

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	server := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		return nil, nil
	}}
	server.AddHostKey(signer)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go serveEchoSSH(listener, server)

	session := service.NewSSHSession()
	addr := listener.Addr().(*net.TCPAddr)
	if err := session.Connect(&model.ClientMessage{
		Host: addr.IP.String(), Port: addr.Port, Username: "test", Password: "test-only",
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, exists := service.GetSession(session.ID); exists {
			session.Close()
		}
	}()
	output := make(chan string, 1)
	go session.ReadOutput(func(data []byte) { output <- string(data) }, func(*model.ServerMessage) {})

	const input = "terminal round trip"
	if err := session.WriteInput([]byte(input)); err != nil {
		t.Fatal(err)
	}
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	got := ""
	for len(got) < len(input) {
		select {
		case chunk := <-output:
			got += chunk
		case <-timeout.C:
			t.Fatalf("timed out waiting for terminal output, got %q", got)
		}
	}
	if got != input {
		t.Fatalf("terminal output = %q, want %q", got, input)
	}

	session.Close()
	if _, exists := service.GetSession(session.ID); exists {
		t.Fatal("closed session is still available")
	}
}

func serveEchoSSH(listener net.Listener, config *ssh.ServerConfig) {
	socket, err := listener.Accept()
	if err != nil {
		return
	}
	defer socket.Close()
	_ = socket.SetDeadline(time.Now().Add(10 * time.Second))
	connection, channels, requests, err := ssh.NewServerConn(socket, config)
	if err != nil {
		return
	}
	defer connection.Close()
	go ssh.DiscardRequests(requests)

	incoming, ok := <-channels
	if !ok {
		return
	}
	channel, requests, err := incoming.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	go func() {
		for request := range requests {
			_ = request.Reply(request.Type == "pty-req" || request.Type == "shell", nil)
		}
	}()
	_, _ = io.Copy(channel, channel)
}
