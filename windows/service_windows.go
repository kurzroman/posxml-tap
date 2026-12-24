package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName    = "posxml-tap"
	serviceAccount = `NT SERVICE\` + serviceName // eigenes Konto mit wenigen Rechten, ohne Passwort
)

func serviceCommand(args []string) error {
	command := ""
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "install":
		return installService(args[1:])
	case "uninstall":
		return uninstallService()
	case "run": // wird von Windows aufgerufen
		c := parseConfig(args[1:])
		log.SetOutput(serviceLog{c.dir})
		return svc.Run(serviceName, &handler{c})
	}
	return errors.New("erwartet: service install --route ... oder service uninstall")
}

func connect() (*mgr.Mgr, error) {
	m, err := mgr.Connect()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return nil, errors.New("bitte in einer PowerShell als Administrator ausführen")
	}
	return m, err
}

func installService(args []string) (err error) {
	c := parseConfig(args)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// Dienste starten in System32, deshalb wird der Ordner absolut gespeichert.
	dir := c.dir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(exe), "recordings")
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return err
	}

	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		s.Close()
		return errors.New("der Dienst ist schon eingerichtet, zuerst: posxml-tap service uninstall")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	runArgs := append([]string{"service", "run"}, args...)
	runArgs = append(runArgs, "--log-dir", dir) // die letzte Angabe gewinnt
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		StartType:        mgr.StartAutomatic,
		DisplayName:      "posxml-tap",
		Description:      "Leitet POSXML-Verkehr zwischen Kasse und Hotelsystem weiter und zeichnet ihn auf.",
		ServiceStartName: serviceAccount,
	}, runArgs...)
	if err != nil {
		return fmt.Errorf("Dienst anlegen: %w", err)
	}
	defer s.Close()
	defer func() {
		if err != nil { // nichts Halbfertiges zurücklassen
			s.Delete()
			err = fmt.Errorf("%w (Dienst wieder entfernt, Details eventuell in %s)", err, dir)
		}
	}()

	if err := grant(exe, "(RX)"); err != nil {
		return err
	}
	if err := grant(dir, "(OI)(CI)(M)"); err != nil {
		return err
	}
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 5 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 86400); err != nil {
		return fmt.Errorf("Neustart nach Absturz einrichten: %w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("Neustart nach Fehler einrichten: %w", err)
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("Dienst starten: %w", err)
	}
	if err := waitFor(s, svc.Running); err != nil {
		return err
	}

	fmt.Printf("Dienst %s läuft und startet künftig mit Windows.\nAufzeichnungen: %s\n", serviceName, dir)
	for _, r := range c.routes {
		host, port, _ := net.SplitHostPort(r.listen)
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			fmt.Printf("Kassen auf anderen Rechnern brauchen eine Firewall-Freigabe, zum Beispiel:\n"+
				"  New-NetFirewallRule -DisplayName \"posxml-tap %[1]s\" -Direction Inbound -Protocol TCP "+
				"-LocalPort %[1]s -Action Allow -Profile Private,Domain\n", port)
		}
	}
	return nil
}

func uninstallService() error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return errors.New("der Dienst ist nicht eingerichtet")
	}
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("Dienst beenden: %w", err)
	}
	if err := waitFor(s, svc.Stopped); err != nil {
		return err
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("Dienst entfernen: %w", err)
	}
	fmt.Printf("Dienst %s entfernt. Die Aufzeichnungen bleiben erhalten.\n", serviceName)
	return nil
}

func waitFor(s *mgr.Service, want svc.State) error {
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		status, err := s.Query()
		if err != nil {
			return err
		}
		if status.State == want {
			return nil
		}
		if want == svc.Running && status.State == svc.Stopped {
			return errors.New("der Dienst hat sich beim Start gleich wieder beendet")
		}
		if time.Now().After(deadline) {
			return errors.New("der Dienst reagiert nicht rechtzeitig")
		}
	}
}

func grant(path, rights string) error {
	icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	out, err := exec.Command(icacls, path, "/grant", serviceAccount+":"+rights).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Rechte für %s setzen: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

type handler struct{ c config }

func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- run(ctx, h.c, func() { close(ready) }) }()

	running := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case <-ready:
			ready = nil
			status <- running
		case err := <-done:
			if err != nil {
				log.Printf("Start fehlgeschlagen: %v", err)
				return true, 1
			}
			return false, 0
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				status <- request.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 10000}
				cancel()
			}
		}
	}
}

// serviceLog ersetzt die Konsole durch eine Tagesdatei im Aufzeichnungsordner.
type serviceLog struct{ dir string }

func (l serviceLog) Write(p []byte) (int, error) {
	name := filepath.Join(l.dir, "service-"+time.Now().Format("2006-01-02")+".log")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return f.Write(p)
}
