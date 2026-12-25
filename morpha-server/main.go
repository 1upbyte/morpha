package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	syscall.Umask(0077)
	if err := mainRun(os.Args[1:]); err != nil {
		slog.Error("morpha-server", "error", err)
		os.Exit(1)
	}
}

func mainRun(args []string) error {
	flags := flag.NewFlagSet("morpha-server", flag.ContinueOnError)
	path := flags.String("config", os.Getenv("MORPHA_CONFIG"), "JSON configuration file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	c, err := loadConfig(*path)
	if err != nil {
		return err
	}
	args = flags.Args()
	command := "serve"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
	}
	if command != "serve" && command != "check" && command != "token" && command != "signature" && command != "gplay-auth" {
		return errors.New("usage: morpha-server [-config FILE] [serve | check | token add NAME [--stdin] | token revoke NAME | token list | signature list | signature revoke PACKAGE | gplay-auth EMAIL [OAUTH_TOKEN | --stdin]]")
	}
	if command == "gplay-auth" {
		return gplayAuthCommand(c, args)
	}
	s, err := openStore(c.DataDir)
	if err != nil {
		return err
	}
	defer s.db.Close()
	if command == "token" {
		return tokenCommand(s, c, args)
	}
	if command == "signature" {
		return signatureCommand(s, args)
	}
	lock, err := os.OpenFile(filepath.Join(c.DataDir, "server.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another server/check is already using this data_dir")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	checkCtx, stopCheck := context.WithTimeout(ctx, 30*time.Second)
	defer stopCheck()
	engine, err := newJavaEngine(checkCtx, c)
	if err != nil {
		return err
	}
	client, err := newDownloadClient(c.ProxyURL)
	if err != nil {
		return err
	}
	a, err := newService(c, s, engine, client)
	if err != nil {
		return err
	}
	if err = engine.check(checkCtx); err != nil {
		return err
	}
	stopCheck()
	if command == "check" {
		fmt.Println("keystore, Morphe CLI and NSjail checks passed")
		return nil
	}
	if err = s.syncTokens(c.Tokens); err != nil {
		return err
	}
	var count int
	if err = s.db.QueryRow(`SELECT count(*) FROM tokens`).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return errors.New("at least one access token is required; configure tokens or use token add")
	}
	if err = a.startup(); err != nil {
		return err
	}
	if err = a.cleanup(time.Now()); err != nil {
		return err
	}
	workers := a.run(ctx)
	server := &http.Server{Addr: c.Listen, Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, DisableGeneralOptionsHandler: true}
	serveErr := make(chan error, 1)
	go func() { slog.Info("server listening", "address", c.Listen); serveErr <- server.ListenAndServe() }()
	select {
	case <-ctx.Done():
	case err = <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		cancel()
	}
	cancel()
	shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		server.Close()
	}
	workers.Wait()
	return err
}

func tokenCommand(s *Store, c Config, args []string) error {
	if len(args) == 0 {
		return errors.New("token command requires add, revoke or list")
	}
	switch args[0] {
	case "add":
		if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[2] != "--stdin") {
			return errors.New("usage: token add NAME [--stdin]")
		}
		if _, ok := c.Tokens[args[1]]; ok {
			return errors.New("token name is managed in configuration")
		}
		var secret string
		if len(args) == 3 {
			b, err := io.ReadAll(io.LimitReader(os.Stdin, 514))
			if err != nil {
				return err
			}
			secret = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		} else {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			secret = base64.RawURLEncoding.EncodeToString(b)
		}
		if err := s.addToken(args[1], secret); err != nil {
			return err
		}
		fmt.Println(secret)
		return nil
	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: token revoke NAME")
		}
		if _, ok := c.Tokens[args[1]]; ok {
			return errors.New("remove configured tokens from configuration and restart")
		}
		return s.revokeToken(args[1])
	case "list":
		if len(args) != 1 {
			return errors.New("usage: token list")
		}
		rows, err := s.db.Query(`SELECT name,source FROM tokens ORDER BY name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		tokens := []map[string]string{}
		for rows.Next() {
			var name, source string
			if err = rows.Scan(&name, &source); err != nil {
				return err
			}
			tokens = append(tokens, map[string]string{"name": name, "source": source})
		}
		if err = rows.Err(); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(tokens)
	default:
		return errors.New("unknown token command")
	}
}

func signatureCommand(s *Store, args []string) error {
	if len(args) == 0 {
		return errors.New("signature command requires list or revoke")
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("usage: signature list")
		}
		rows, err := s.db.Query(`SELECT package_name,cert_sha256,first_seen_at FROM package_signatures ORDER BY package_name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		pins := []map[string]any{}
		for rows.Next() {
			var pkg, cert string
			var seen int64
			if err = rows.Scan(&pkg, &cert, &seen); err != nil {
				return err
			}
			pins = append(pins, map[string]any{
				"package_name":  pkg,
				"cert_sha256":   cert,
				"first_seen_at": seen,
			})
		}
		if err = rows.Err(); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(pins)
	case "revoke":
		if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
			return errors.New("usage: signature revoke PACKAGE")
		}
		res, err := s.db.Exec(`DELETE FROM package_signatures WHERE package_name=?`, strings.TrimSpace(args[1]))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return fmt.Errorf("no pinned signature found for %s", strings.TrimSpace(args[1]))
		}
		return err
	default:
		return errors.New("unknown signature command")
	}
}

func gplayAuthCommand(c Config, args []string) error {
	if len(args) != 2 {
		return errors.New("usage: gplay-auth EMAIL [OAUTH_TOKEN | --stdin]")
	}
	email := strings.TrimSpace(args[0])
	if email == "" {
		return errors.New("email is required")
	}
	oauthToken := args[1]
	if oauthToken == "--stdin" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			return err
		}
		oauthToken = strings.TrimSpace(string(b))
	}
	if oauthToken == "" {
		return errors.New("oauth_token is required")
	}
	client, err := newDownloadClient(c.ProxyURL)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	aas, err := exchangeGPlayOAuthToken(ctx, client, c.GPlayURL, email, oauthToken, c.GPlaySDKVersion)
	if err != nil {
		return err
	}
	fmt.Println(aas)
	return nil
}
