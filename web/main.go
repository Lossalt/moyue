// Command moyue-web is the native Go backend of 墨阅 (Moyue), a lightweight
// EPUB reader for fnOS. It serves the embedded frontend and a JSON API from a
// single static binary and stores only files on disk.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"moyue-web/internal/server"
)

//go:embed all:frontend
var embeddedFrontend embed.FS

func main() {
	logger := log.New(os.Stderr, "moyue: ", log.LstdFlags)
	if err := run(logger, os.Args[1:]); err != nil {
		logger.Printf("启动失败: %v", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// defaultLibraryDir returns the first existing directory listed in
// TRIM_DATA_SHARE_PATHS (colon-separated), falling back to <data>/library.
func defaultLibraryDir(dataDir string) string {
	if paths := strings.TrimSpace(os.Getenv("TRIM_DATA_SHARE_PATHS")); paths != "" {
		for _, p := range strings.Split(paths, ":") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return p
			}
		}
	}
	return filepath.Join(dataDir, "library")
}

func run(logger *log.Logger, args []string) error {
	fl := flag.NewFlagSet("moyue-web", flag.ContinueOnError)
	fl.SetOutput(os.Stderr)
	listen := fl.String("listen", envOr("MOYUE_LISTEN", ":8080"), "TCP listen address")
	socket := fl.String("socket", envOr("MOYUE_SOCKET", ""), "unix socket path; overrides -listen")
	data := fl.String("data", envOr("MOYUE_DATA_DIR", envOr("TRIM_PKGVAR", "./data")), "persistent data directory")
	library := fl.String("library", envOr("MOYUE_LIBRARY_DIR", ""), "EPUB library directory (default: first existing TRIM_DATA_SHARE_PATHS entry or <data>/library)")
	if err := fl.Parse(args); err != nil {
		return err
	}

	libDir := strings.TrimSpace(*library)
	if libDir == "" {
		libDir = defaultLibraryDir(*data)
	}

	sub, err := fs.Sub(embeddedFrontend, "frontend")
	if err != nil {
		return fmt.Errorf("无法读取内嵌前端资源: %w", err)
	}
	srv, err := server.New(server.Options{
		DataDir:    *data,
		LibraryDir: libDir,
		Static:     sub,
		Version:    server.Version,
		Logger:     logger,
	})
	if err != nil {
		return err
	}

	var (
		ln     net.Listener
		remove string
	)
	if *socket != "" {
		sock := *socket
		if st, err := os.Lstat(sock); err == nil {
			if st.Mode()&os.ModeSocket == 0 {
				return fmt.Errorf("socket 路径 %s 已存在且不是 socket", sock)
			}
			if err := os.Remove(sock); err != nil {
				return fmt.Errorf("无法删除旧 socket %s: %w", sock, err)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("无法检查 socket 路径 %s: %w", sock, err)
		}
		if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
			return fmt.Errorf("无法创建 socket 目录: %w", err)
		}
		ln, err = net.Listen("unix", sock)
		if err != nil {
			return fmt.Errorf("无法监听 unix socket %s: %w", sock, err)
		}
		// Allow the gateway process (possibly another user) to connect.
		_ = os.Chmod(sock, 0o666)
		remove = sock
	} else {
		ln, err = net.Listen("tcp", *listen)
		if err != nil {
			return fmt.Errorf("无法监听 %s: %w", *listen, err)
		}
	}
	if remove != "" {
		defer func() { _ = os.Remove(remove) }()
	}

	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          logger,
	}

	where := *listen
	if *socket != "" {
		where = "unix:" + *socket
	}
	logger.Printf("墨阅已启动 version=%s listen=%s data=%s library=%s", server.Version, where, *data, libDir)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()

	select {
	case <-ctx.Done():
		logger.Printf("收到退出信号，正在关闭")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("关闭超时，强制退出: %v", err)
			_ = httpSrv.Close()
		}
		<-serveErr
		return nil
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
