package admin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"comic-opds/internal/archive"
)

// OptimizeRequest specifies a background optimization run from the Admin UI.
type OptimizeRequest struct {
	TargetPath     string
	DisplayTarget  string
	MaxWidth       int
	Quality        int
	BackupDir      string
	DryRun         bool
	DeleteOriginal bool
}

// OptimizeStatus is a JSON-serializable snapshot of the optimizer job state.
type OptimizeStatus struct {
	State         string   `json:"state"` // idle, running, done, cancelled, error
	Target        string   `json:"target"`
	DryRun        bool     `json:"dry_run"`
	CurrentFile   string   `json:"current_file"`
	FileIndex     int      `json:"file_index"`
	TotalFiles    int      `json:"total_files"`
	PageDone      int      `json:"page_done"`
	PageTotal     int      `json:"page_total"`
	Converted     int      `json:"converted"`
	Skipped       int      `json:"skipped"`
	Failed        int      `json:"failed"`
	BytesBefore   int64    `json:"bytes_before"`
	BytesAfter    int64    `json:"bytes_after"`
	StartedAt     string   `json:"started_at,omitempty"`
	Elapsed       string   `json:"elapsed,omitempty"`
	Error         string   `json:"error,omitempty"`
	Logs          []string `json:"logs"`
}

const maxOptimizeLogs = 80

// Optimizer manages a single background Raspberry-Pi-safe (1 worker) optimization job.
type Optimizer struct {
	mu       sync.Mutex
	status   OptimizeStatus
	started  time.Time
	finished time.Time
	cancel   context.CancelFunc
	doneCh   chan struct{}
}

// NewOptimizer creates an idle background optimizer.
func NewOptimizer() *Optimizer {
	return &Optimizer{
		status: OptimizeStatus{State: "idle"},
	}
}

// Status returns a snapshot of the current or most recent job.
func (o *Optimizer) Status() OptimizeStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := o.status
	if len(o.status.Logs) > 0 {
		cp.Logs = make([]string, len(o.status.Logs))
		copy(cp.Logs, o.status.Logs)
	}
	if !o.started.IsZero() {
		if cp.State == "running" {
			cp.Elapsed = time.Since(o.started).Round(time.Second).String()
		} else if !o.finished.IsZero() {
			cp.Elapsed = o.finished.Sub(o.started).Round(time.Second).String()
		}
	}
	return cp
}

// Start launches a new single-worker optimization job in the background.
func (o *Optimizer) Start(req OptimizeRequest) error {
	if !req.DryRun {
		checkDir := req.TargetPath
		if st, err := os.Stat(checkDir); err == nil && !st.IsDir() {
			checkDir = filepath.Dir(checkDir)
		}
		if err := CheckWritableDir(checkDir); err != nil {
			return fmt.Errorf("sin permiso de escritura en %s (%v). Ejecuta install-systemd.sh para alinear permisos", checkDir, err)
		}
	}

	o.mu.Lock()
	if o.status.State == "running" {
		o.mu.Unlock()
		return errors.New("ya hay una optimización en curso")
	}

	ctx, cancel := context.WithCancel(context.Background())
	o.cancel = cancel
	o.doneCh = make(chan struct{})
	o.started = time.Now()
	o.finished = time.Time{}
	o.status = OptimizeStatus{
		State:     "running",
		Target:    req.DisplayTarget,
		DryRun:    req.DryRun,
		StartedAt: o.started.Format("15:04:05"),
		Logs:      []string{fmt.Sprintf("[%s] Escaneando %s ...", o.started.Format("15:04:05"), req.DisplayTarget)},
	}
	o.mu.Unlock()

	go o.run(ctx, req)
	return nil
}

// Cancel requests cancellation of the active job.
func (o *Optimizer) Cancel() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.status.State != "running" || o.cancel == nil {
		return false
	}
	o.cancel()
	o.appendLogLocked("Cancelación solicitada; deteniendo al terminar la página actual...")
	return true
}

// Close cancels any running job and waits briefly for cleanup on shutdown.
func (o *Optimizer) Close() {
	o.mu.Lock()
	cancel := o.cancel
	doneCh := o.doneCh
	o.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	}
}

func (o *Optimizer) appendLogLocked(line string) {
	o.status.Logs = append(o.status.Logs, line)
	if len(o.status.Logs) > maxOptimizeLogs {
		o.status.Logs = o.status.Logs[len(o.status.Logs)-maxOptimizeLogs:]
	}
}

func (o *Optimizer) run(ctx context.Context, req OptimizeRequest) {
	defer func() {
		o.mu.Lock()
		o.finished = time.Now()
		o.cancel = nil
		if o.doneCh != nil {
			close(o.doneCh)
			o.doneCh = nil
		}
		o.mu.Unlock()
	}()

	files, err := collectComics(req.TargetPath, req.BackupDir)
	if err != nil {
		o.mu.Lock()
		o.status.State = "error"
		o.status.Error = err.Error()
		o.appendLogLocked("ERROR: " + err.Error())
		o.mu.Unlock()
		return
	}

	o.mu.Lock()
	o.status.TotalFiles = len(files)
	o.appendLogLocked(fmt.Sprintf("Encontrados %d cómics (modo 1 worker seguro para Raspberry Pi).", len(files)))
	o.mu.Unlock()

	opts := archive.ConvertOptions{
		DryRun:          req.DryRun,
		DeleteOriginal:  req.DeleteOriginal,
		BackupDir:       req.BackupDir,
		IncludeNonSolid: true,
		IncludeZIP:      req.MaxWidth > 0,
		MaxWidth:        req.MaxWidth,
		Quality:         req.Quality,
		Workers:         1, // Always 1 sequential worker inside the live server
		OnPage: func(done, total int) {
			o.mu.Lock()
			o.status.PageDone = done
			o.status.PageTotal = total
			o.mu.Unlock()
		},
	}

	for i, f := range files {
		if ctx.Err() != nil {
			o.mu.Lock()
			o.status.State = "cancelled"
			o.status.CurrentFile = ""
			o.appendLogLocked("Optimización cancelada por el usuario.")
			o.mu.Unlock()
			return
		}

		base := filepath.Base(f)
		o.mu.Lock()
		o.status.FileIndex = i + 1
		o.status.CurrentFile = base
		o.status.PageDone = 0
		o.status.PageTotal = 0
		o.mu.Unlock()

		start := time.Now()
		res, err := archive.ConvertToCBZContext(ctx, f, opts)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				o.mu.Lock()
				o.status.State = "cancelled"
				o.status.CurrentFile = ""
				o.appendLogLocked("Cancelado durante " + base + " (archivos temporales limpiados).")
				o.mu.Unlock()
				return
			}
			o.mu.Lock()
			o.status.Failed++
			o.appendLogLocked(fmt.Sprintf("[ERROR] %s: %v", base, err))
			o.mu.Unlock()
			continue
		}

		o.mu.Lock()
		if res.Skipped {
			o.status.Skipped++
			o.appendLogLocked(fmt.Sprintf("[OMITIDO] %s (%s)", base, res.SkipReason))
		} else {
			o.status.Converted++
			if req.DryRun {
				o.appendLogLocked(fmt.Sprintf("[SIMULACIÓN] %s (%d pgs, %.1f MB)", base, res.Pages, float64(res.SourceBytes)/(1024*1024)))
			} else {
				o.status.BytesBefore += res.SourceBytes
				o.status.BytesAfter += res.DestBytes
				pct := 0.0
				if res.SourceBytes > 0 {
					pct = (1.0 - float64(res.DestBytes)/float64(res.SourceBytes)) * 100.0
				}
				o.appendLogLocked(fmt.Sprintf("[OK] %s: %.1f MB -> %.1f MB (%.0f%% menos, %s)",
					base, float64(res.SourceBytes)/(1024*1024), float64(res.DestBytes)/(1024*1024), pct, time.Since(start).Round(time.Second)))
			}
		}
		o.mu.Unlock()
	}

	o.mu.Lock()
	o.status.State = "done"
	o.status.CurrentFile = ""
	o.appendLogLocked(fmt.Sprintf("Completado: %d convertidos, %d omitidos, %d errores.",
		o.status.Converted, o.status.Skipped, o.status.Failed))
	o.mu.Unlock()
}

// CheckWritableDir tests whether the current process can create a file inside dir.
func CheckWritableDir(dir string) error {
	f, err := os.CreateTemp(dir, ".comic-opds-rwcheck-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func collectComics(target string, skipDir string) ([]string, error) {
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
			if p != target && (strings.HasPrefix(d.Name(), ".") || (skipDir != "" && d.Name() == skipDir)) {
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
