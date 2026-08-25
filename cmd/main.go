package main

import (
	"fmt"
	"github.com/Aoi-hosizora/ahlib-more/xpflag"
	"github.com/Aoi-hosizora/ahlib/xmodule"
	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/apidoc"
	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/module"
	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/module/sn"
	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/xrayproxy"
	"github.com/Aoi-hosizora/manhuagui-api/internal/server"
	"log"
	"os"
	"path/filepath"
	"syscall"
)

var (
	fConfig = xpflag.Cmd().StringP("config", "c", "./config.yaml", "config file path")
	fHelp   = xpflag.Cmd().BoolP("help", "h", false, "show help")
)

// acquireSingleInstanceLock takes an exclusive flock on a lock file so that
// two instances (e.g. a system and a user systemd service, or a manual
// process) can never run at the same time. The lock is released automatically
// when the process exits, including on SIGKILL.
func acquireSingleInstanceLock() (release func()) {
	lockPath := filepath.Join(os.TempDir(), "manhuagui_api.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		log.Fatalf("Failed to open lock file %s: %v", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		log.Fatalf("Another manhuagui_api instance is already running (lock %s held), refusing to start. "+
			"If you have both a system and a user systemd service, keep only one.", lockPath)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func main() {
	// flag
	if xpflag.MustParse(); *fHelp {
		xpflag.PrintUsage()
		return
	}

	// single instance lock
	releaseLock := acquireSingleInstanceLock()
	defer releaseLock()

	// module
	err := module.Provide(*fConfig)
	if err != nil {
		log.Fatalln("Failed to provide all modules:", err)
	}

	// document
	err = apidoc.UpdateAndSave()
	if err != nil {
		log.Fatalln("Failed to save api document:", err)
	}

	// server
	s, err := server.NewServer()
	if err != nil {
		log.Fatalln("Failed to create server:", err)
	}

	// proxy manager (xray subscription proxy; non-fatal on failure)
	pm := xmodule.MustGetByName(sn.SProxyManager).(*xrayproxy.Manager)
	pm.Start()
	defer pm.Stop()

	// start
	fmt.Println()
	s.Serve()
}
