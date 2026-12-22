package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"comic-opds/internal/admin"
	"comic-opds/internal/archive"
	"comic-opds/internal/auth"
	"comic-opds/internal/cache"
	"comic-opds/internal/config"
	"comic-opds/internal/opds"
)

var version = "0.1.0"

const defaultConfigPath = "/etc/comic-opds/config.toml"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[comic-opds] ")

	if len(os.Args) < 2 {
		if err := runServe(nil); err != nil {
			log.Fatal(err)
		}
		return
	}

	switch os.Args[1] {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "init":
		if err := runInit(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "set-password":
		if err := runSetPassword(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "inspect":
		if err := runInspect(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "convert-solid":
		if err := runConvertSolid(os.Args[2:], false); err != nil {
			log.Fatal(err)
		}
	case "optimize":
		if err := runConvertSolid(os.Args[2:], true); err != nil {
			log.Fatal(err)
		}
	case "print-roots":
		if err := runPrintRoots(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "version", "-v", "--version":
		fmt.Printf("comic-opds %s\n", version)
	case "help", "-h", "--help":
		printUsage()
	default:
		// Support passing flags directly (e.g. comic-opds -config ./config.toml)
		if strings.HasPrefix(os.Args[1], "-") {
			if err := runServe(os.Args[1:]); err != nil {
				log.Fatal(err)
			}
			return
		}
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `comic-opds %s — lightweight filesystem-first OPDS-PSE server for comics

Usage:
  comic-opds serve [-config /etc/comic-opds/config.toml] [-verbose]
  comic-opds init [-config /etc/comic-opds/config.toml] [-force]
  comic-opds set-password -role admin|opds [-user name] [-config /etc/comic-opds/config.toml]
  comic-opds inspect [-only-solid] <file-or-dir>
  comic-opds convert-solid [-dry-run] [-backup-dir bk] [-delete-original] [-all-cbr] [-max-width N] [-quality 82] [-workers 1] <file-or-dir>
  comic-opds optimize [-max-width 2000] [-quality 82] [-workers 1] [-dry-run] [-backup-dir bk] [-delete-original] <file-or-dir>
  comic-opds version
`, version)
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.toml")
	force := fs.Bool("force", false, "overwrite existing config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if !*force {
		if _, err := os.Stat(*cfgPath); err == nil {
			return fmt.Errorf("config already exists at %s (use -force to overwrite)", *cfgPath)
		}
	}
	if err := config.SaveAtomic(*cfgPath, config.Default()); err != nil {
		return err
	}
	fmt.Printf("Initialized config at %s (mode 0600)\n", *cfgPath)
	return nil
}

func runSetPassword(args []string) error {
	fs := flag.NewFlagSet("set-password", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.toml")
	role := fs.String("role", "admin", "credential role to update: admin or opds")
	user := fs.String("user", "", "optional new username for the role")
	if err := fs.Parse(args); err != nil {
		return err
	}

	roleVal := strings.ToLower(strings.TrimSpace(*role))
	if roleVal != "admin" && roleVal != "opds" {
		return fmt.Errorf("invalid -role %q (expected 'admin' or 'opds')", *role)
	}

	mgr, err := config.LoadManager(*cfgPath, true)
	if err != nil {
		return err
	}

	password, err := promptPassword(roleVal)
	if err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}

	err = mgr.Update(func(c *config.Config) error {
		switch roleVal {
		case "admin":
			if strings.TrimSpace(*user) != "" {
				c.Admin.Username = strings.TrimSpace(*user)
			}
			c.Admin.PasswordHash = hash
		case "opds":
			if strings.TrimSpace(*user) != "" {
				c.OPDS.Username = strings.TrimSpace(*user)
			}
			c.OPDS.PasswordHash = hash
			c.OPDS.AuthEnabled = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("Updated %s credentials in %s\n", roleVal, *cfgPath)
	return nil
}

func promptPassword(role string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		scanner := bufio.NewScanner(os.Stdin)
		if !scanner.Scan() {
			return "", errors.New("no password provided on stdin")
		}
		pass := strings.TrimRight(scanner.Text(), "\r\n")
		if len(pass) == 0 {
			return "", errors.New("password cannot be empty")
		}
		return pass, nil
	}

	fmt.Fprintf(os.Stderr, "New %s password: ", role)
	p1, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if len(p1) == 0 {
		return "", errors.New("password cannot be empty")
	}

	fmt.Fprintf(os.Stderr, "Confirm %s password: ", role)
	p2, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(p1) != string(p2) {
		return "", errors.New("passwords do not match")
	}
	return string(p1), nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.toml")
	verbose := fs.Bool("verbose", false, "log every HTTP request to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}

	mgr, err := config.LoadManager(*cfgPath, true)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cfg := mgr.Get()

	scratchDir := filepath.Join(cfg.Cache.Dir, "scratch")
	thumbDir := filepath.Join(cfg.Cache.Dir, "thumbs")
	metaPath := filepath.Join(cfg.Cache.Dir, "metadata.json")

	scratch, err := archive.NewScratchCache(scratchDir, cfg.Cache.MaxScratchMB*1024*1024)
	if err != nil {
		return err
	}
	engine := archive.NewEngine(scratch, cfg.Cache.MaxOpenArchives)
	defer engine.Close()

	metaCache := cache.NewMetadataCache(metaPath, cfg.Cache.MaxMetadataItems, cfg.Cache.PersistMetadata)
	defer metaCache.Close()

	thumbCache, err := cache.NewThumbnailCache(
		thumbDir,
		cfg.Cache.ThumbWidth,
		cfg.Cache.ThumbQuality,
		cfg.Cache.MaxThumbMB*1024*1024,
		engine,
	)
	if err != nil {
		return err
	}

	authCache := auth.NewBasicAuthCache(10 * time.Minute)
	sessions := auth.NewSessionManager("comic_opds_admin", 12*time.Hour)

	mgr.OnChange(func(next config.Config) {
		authCache.Invalidate()
		scratch.SetMaxBytes(next.Cache.MaxScratchMB * 1024 * 1024)
		engine.SetMaxOpen(next.Cache.MaxOpenArchives)
		metaCache.UpdateConfig(next.Cache.MaxMetadataItems, next.Cache.PersistMetadata)
		thumbCache.UpdateConfig(next.Cache.ThumbWidth, next.Cache.ThumbQuality, next.Cache.MaxThumbMB*1024*1024)
	})

	opdsHandler := opds.NewHandler(mgr, authCache, engine, metaCache, thumbCache)
	adminHandler, err := admin.NewHandler(mgr, sessions, authCache, metaCache, thumbCache, scratch)
	if err != nil {
		return err
	}
	defer adminHandler.Close()

	if cfg.Admin.PasswordHash == "" {
		log.Printf("WARNING: admin password is not set; /admin is disabled until you run: comic-opds set-password -role admin -config %s", *cfgPath)
	}
	if cfg.OPDS.AuthEnabled && cfg.OPDS.PasswordHash == "" {
		log.Printf("WARNING: OPDS auth is enabled without a reader password; run: comic-opds set-password -role opds -config %s", *cfgPath)
	}

	wrapLog := func(tag string, h http.Handler) http.Handler {
		if *verbose {
			return logMiddleware(tag, h)
		}
		return h
	}

	var servers []*http.Server
	if cfg.OPDS.Listen == cfg.Admin.Listen {
		mux := http.NewServeMux()
		opdsHandler.Routes(mux, true)
		adminHandler.Routes(mux, false)
		servers = append(servers, newHTTPServer(cfg.OPDS.Listen, wrapLog("http", mux)))
		log.Printf("Listening (OPDS + Admin) on %s", cfg.OPDS.Listen)
	} else {
		opdsMux := http.NewServeMux()
		opdsHandler.Routes(opdsMux, true)
		servers = append(servers, newHTTPServer(cfg.OPDS.Listen, wrapLog("opds", opdsMux)))

		adminMux := http.NewServeMux()
		adminHandler.Routes(adminMux, true)
		servers = append(servers, newHTTPServer(cfg.Admin.Listen, wrapLog("admin", adminMux)))

		log.Printf("OPDS listening on %s", cfg.OPDS.Listen)
		log.Printf("Admin UI listening on %s", cfg.Admin.Listen)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		var certFile, keyFile string
		if i == 0 {
			certFile, keyFile = cfg.OPDS.CertFile, cfg.OPDS.KeyFile
		} else {
			certFile, keyFile = cfg.Admin.CertFile, cfg.Admin.KeyFile
		}
		wg.Add(1)
		go func(s *http.Server, cert, key string) {
			defer wg.Done()
			var err error
			if cert != "" && key != "" {
				err = s.ListenAndServeTLS(cert, key)
			} else {
				err = s.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("server %s: %w", s.Addr, err)
			}
		}(srv, certFile, keyFile)
	}

	select {
	case <-ctx.Done():
		log.Println("Shutting down gracefully...")
	case err := <-errCh:
		stop()
		return err
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown %s: %v", srv.Addr, err)
		}
	}
	wg.Wait()
	return nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func logMiddleware(tag string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %d %s %s (%s) from=%s", tag, rec.status, r.Method, r.URL.RequestURI(), time.Since(start).Round(time.Millisecond), r.RemoteAddr)
	})
}

func collectComicFiles(target string, skipDirName string) ([]string, error) {
	st, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return []string{target}, nil
	}
	var files []string
	err = filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != target && (strings.HasPrefix(d.Name(), ".") || (skipDirName != "" && d.Name() == skipDirName)) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if archive.IsComicExtension(d.Name()) {
			files = append(files, p)
		}
		return nil
	})
	return files, err
}

func runInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	onlySolid := fs.Bool("only-solid", false, "only print solid RAR archives")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: comic-opds inspect [-only-solid] <file-or-dir>")
	}

	files, err := collectComicFiles(fs.Arg(0), "bk")
	if err != nil {
		return err
	}

	var totalZip, totalRar, totalSolid, totalErr int
	for _, f := range files {
		info, err := archive.Inspect(f)
		if err != nil {
			totalErr++
			if !*onlySolid {
				fmt.Printf("[ERROR] %s (%v)\n", f, err)
			}
			continue
		}
		sizeMB := float64(info.FileSize) / (1024 * 1024)
		switch {
		case info.Format == archive.FormatZIP:
			totalZip++
			if !*onlySolid {
				fmt.Printf("[ZIP]   %4d pgs  %6.1f MB  %s\n", len(info.Pages), sizeMB, f)
			}
		case info.Solid:
			totalSolid++
			fmt.Printf("[SOLID] %4d pgs  %6.1f MB  %s\n", len(info.Pages), sizeMB, f)
		default:
			totalRar++
			if !*onlySolid {
				fmt.Printf("[RAR]   %4d pgs  %6.1f MB  %s\n", len(info.Pages), sizeMB, f)
			}
		}
	}

	fmt.Printf("\nResumen: %d archivos (%d ZIP/CBZ, %d RAR no-sólido, %d RAR SÓLIDO, %d errores)\n",
		len(files), totalZip, totalRar, totalSolid, totalErr)
	return nil
}

func runConvertSolid(args []string, optimizeMode bool) error {
	cmdName := "convert-solid"
	defaultMaxWidth := 0
	defaultAllCBR := false
	defaultIncludeZIP := false
	if optimizeMode {
		cmdName = "optimize"
		defaultMaxWidth = 2000
		defaultAllCBR = true
		defaultIncludeZIP = true
	}

	fs := flag.NewFlagSet(cmdName, flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "preview conversions without modifying files")
	backupDir := fs.String("backup-dir", "bk", "subdirectory in the same folder to move original files (empty to leave in place)")
	deleteOrig := fs.Bool("delete-original", false, "delete original file after verifying the new .cbz")
	allCBR := fs.Bool("all-cbr", defaultAllCBR, "convert all RAR archives, not just solid ones")
	includeZIP := fs.Bool("include-zip", defaultIncludeZIP, "also optimize existing CBZ/ZIP archives when -max-width > 0")
	maxWidth := fs.Int("max-width", defaultMaxWidth, "downscale pages wider than N pixels to JPEG (0 = keep original images)")
	quality := fs.Int("quality", 82, "JPEG quality when downscaling (40-95)")
	workers := fs.Int("workers", 1, "concurrent resize workers (1 = safe low-CPU/RAM mode for Raspberry Pi; use 4-6 on desktop PC)")
	overwrite := fs.Bool("overwrite", false, "overwrite existing .cbz files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: comic-opds %s [-max-width %d] [-quality 82] [-dry-run] [-backup-dir bk] [-delete-original] <file-or-dir>", cmdName, defaultMaxWidth)
	}

	files, err := collectComicFiles(fs.Arg(0), *backupDir)
	if err != nil {
		return err
	}

	opts := archive.ConvertOptions{
		DryRun:          *dryRun,
		DeleteOriginal:  *deleteOrig,
		BackupDir:       *backupDir,
		IncludeNonSolid: *allCBR,
		IncludeZIP:      *includeZIP,
		Overwrite:       *overwrite,
		MaxWidth:        *maxWidth,
		Quality:         *quality,
		Workers:         *workers,
	}

	var converted, skipped, failed int
	var totalBefore, totalAfter int64
	for _, f := range files {
		start := time.Now()
		res, err := archive.ConvertToCBZ(f, opts)
		if err != nil {
			failed++
			fmt.Printf("[ERROR] %s: %v\n", f, err)
			continue
		}
		if res.Skipped {
			skipped++
			continue
		}
		converted++
		if *dryRun {
			note := ""
			if *deleteOrig {
				note = ", borraría original"
			} else if res.BackupPath != "" {
				note = ", movería original a " + res.BackupPath
			}
			fmt.Printf("[DRY-RUN] %s -> %s (%d pgs, %.1f MB, solid=%v, max-width=%d%s)\n",
				res.SourcePath, res.DestPath, res.Pages, float64(res.SourceBytes)/(1024*1024), res.Solid, *maxWidth, note)
		} else {
			totalBefore += res.SourceBytes
			totalAfter += res.DestBytes
			note := ""
			if *deleteOrig {
				note = ", original borrado"
			} else if res.BackupPath != "" {
				note = ", original -> " + res.BackupPath
			}
			pct := 0.0
			if res.SourceBytes > 0 {
				pct = (1.0 - float64(res.DestBytes)/float64(res.SourceBytes)) * 100.0
			}
			fmt.Printf("[OK] %s -> %s (%d pgs, %d reescaladas, %.1f MB -> %.1f MB [%.0f%% menos], %s%s)\n",
				res.SourcePath, res.DestPath, res.Pages, res.ResizedPages,
				float64(res.SourceBytes)/(1024*1024), float64(res.DestBytes)/(1024*1024), pct,
				time.Since(start).Round(time.Millisecond), note)
		}
	}

	if !*dryRun && totalBefore > 0 {
		pct := (1.0 - float64(totalAfter)/float64(totalBefore)) * 100.0
		fmt.Printf("\nResumen: %d convertidos, %d omitidos, %d errores | %.1f MB -> %.1f MB (%.0f%% ahorro)\n",
			converted, skipped, failed,
			float64(totalBefore)/(1024*1024), float64(totalAfter)/(1024*1024), pct)
	} else {
		fmt.Printf("\nResumen: %d convertidos, %d omitidos, %d errores\n", converted, skipped, failed)
	}
	if failed > 0 {
		return fmt.Errorf("%d conversions failed", failed)
	}
	return nil
}

func runPrintRoots(args []string) error {
	fs := flag.NewFlagSet("print-roots", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.toml")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	for _, rt := range cfg.Roots {
		fmt.Println(rt.Path)
	}
	return nil
}
