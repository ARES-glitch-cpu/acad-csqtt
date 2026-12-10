package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type LogLine struct {
	Time    string `json:"time"`
	Message string `json:"message"`
	Level   string `json:"level"`
}
type State struct {
	Status         string    `json:"status"`
	Message        string    `json:"message"`
	Active         int       `json:"active"`
	Upload         uint64    `json:"upload"`
	Download       uint64    `json:"download"`
	UploadKbps     float64   `json:"uploadKbps"`
	DownloadKbps   float64   `json:"downloadKbps"`
	StreamsActive  int       `json:"streamsActive"`
	StreamsLimit   int       `json:"streamsLimit"`
	StreamsCeiling int       `json:"streamsCeiling"`
	StreamsWaiting int       `json:"streamsWaiting"`
	IP             string    `json:"ip"`
	Ready          bool      `json:"ready"`
	Logs           []LogLine `json:"logs"`
	Revision       uint64    `json:"revision"`
	Update         *Update   `json:"update"`
	UpdateChecking bool      `json:"updateChecking"`
	UpdateMessage  string    `json:"updateMessage"`
}
type process struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
	write sync.Mutex
}

func (p *process) send(line string) {
	p.write.Lock()
	defer p.write.Unlock()
	io.WriteString(p.stdin, line+"\n")
}

type Manager struct {
	mu                  sync.Mutex
	Directory, Version  string
	state               State
	core, helper        *process
	session             uint64
	profile             Profile
	port                int
	upstreamPort        int
	upstreamPorts       []int
	configIP, configDNS string
	ready               bool
	internetChecking    bool
	bypass              []string
	secrets             []string
	ctx                 context.Context
	cancel              context.CancelFunc
	stopDone            chan struct{}
}

func NewManager(directory, version string) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{Directory: directory, Version: version, state: State{Status: "offline", Message: "Готов к подключению", Logs: []LogLine{}}, ctx: ctx, cancel: cancel}
}
func (m *Manager) Snapshot() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state
	s.Logs = append([]LogLine{}, s.Logs...)
	return s
}
func (m *Manager) set(status, message string) {
	m.state.Status = status
	m.state.Message = message
	m.state.Revision++
}

var secretPattern = regexp.MustCompile(`(?i)(access_token|client_secret|password|secret)=([^\s&]+)`)

func (m *Manager) log(line string) {
	for _, secret := range m.secrets {
		if secret != "" {
			line = strings.ReplaceAll(line, secret, "[скрыто]")
		}
	}
	line = secretPattern.ReplaceAllString(line, "$1=[скрыто]")
	level := "info"
	lower := strings.ToLower(line)
	if strings.Contains(lower, "ошиб") || strings.Contains(lower, "failed") || strings.Contains(lower, "fatal") {
		level = "error"
	}
	m.state.Logs = append(m.state.Logs, LogLine{time.Now().Format("15:04:05"), line, level})
	if len(m.state.Logs) > 400 {
		copy(m.state.Logs, m.state.Logs[len(m.state.Logs)-400:])
		m.state.Logs = m.state.Logs[:400]
	}
	m.state.Revision++
}
func (m *Manager) launch(args, env []string, kind string, session uint64) (*process, error) {
	cmd := exec.Command(args[0], args[1:]...)
	hidden(cmd)
	cmd.Env = env
	stdin, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	reader, writer := io.Pipe()
	cmd.Stdout = writer
	cmd.Stderr = writer
	if e = cmd.Start(); e != nil {
		stdin.Close()
		reader.Close()
		writer.Close()
		return nil, e
	}
	p := &process{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			m.consume(session, kind, scanner.Text())
		}
		reader.Close()
	}()
	go func() {
		e := cmd.Wait()
		writer.Close()
		stdin.Close()
		close(p.done)
		m.mu.Lock()
		current := m.session == session && m.state.Status != "stopping"
		if current {
			m.log(fmt.Sprintf("%s завершился: %v", kind, e))
		}
		m.mu.Unlock()
		if current {
			m.Stop()
		}
	}()
	return p, nil
}
func (m *Manager) Start(p Profile) error {
	if p.Provider == "mtslink" {
		return m.startMTS(p)
	}
	hashes, e := p.Validate()
	if e != nil {
		return e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.core != nil || m.state.Status == "stopping" {
		return errors.New("Дождитесь завершения текущего подключения.")
	}
	for _, name := range []string{CoreBinaryName(), HelperBinaryName()} {
		if _, e := os.Stat(filepath.Join(m.Directory, "bin", name)); e != nil {
			return fmt.Errorf("Не найден bin/%s. Распакуйте архив целиком.", name)
		}
	}
	for _, port := range []string{p.SocksPort, p.HTTPPort} {
		l, e := net.Listen("tcp4", "127.0.0.1:"+port)
		if e != nil {
			return fmt.Errorf("Локальный порт %s занят.", port)
		}
		l.Close()
	}
	udp, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		return e
	}
	m.port = udp.LocalAddr().(*net.UDPAddr).Port
	udp.Close()
	args, env, e := CoreCommand(m.Directory, p, m.port)
	if e != nil {
		return e
	}
	m.session++
	m.profile = p
	m.ready = false
	m.internetChecking = false
	m.configIP = ""
	m.configDNS = ""
	m.bypass = nil
	m.secrets = []string{p.Password, p.ProxyPassword, p.Salt}
	for _, h := range hashes {
		m.secrets = append(m.secrets, h)
		if len(h) >= 8 {
			m.secrets = append(m.secrets, h[:8])
		}
	}
	sort.Slice(m.secrets, func(i, j int) bool { return len(m.secrets[i]) > len(m.secrets[j]) })
	m.state.Ready = false
	m.state.IP = ""
	m.state.Active = 0
	m.state.Upload = 0
	m.state.Download = 0
	m.core, e = m.launch(args, env, "core", m.session)
	if e != nil {
		return e
	}
	m.set("connecting", "Получаю конфигурацию сервера…")
	m.log("Подключение CSQTT · TURN TCP / 443")
	return nil
}

func (m *Manager) startMTS(p Profile) error {
	if err := p.ValidateMTS(); err != nil {
		return err
	}
	for _, name := range []string{MTSBinaryName(), HelperBinaryName()} {
		if _, err := os.Stat(filepath.Join(m.Directory, "bin", name)); err != nil {
			return fmt.Errorf("Не найден bin/%s. Распакуйте архив MTS Link целиком.", name)
		}
	}
	for _, port := range []string{p.SocksPort, p.HTTPPort} {
		listener, err := net.Listen("tcp4", "127.0.0.1:"+port)
		if err != nil {
			return fmt.Errorf("Локальный порт %s занят.", port)
		}
		listener.Close()
	}
	channelCount, err := parseVP8ChannelCount(p.VP8Channels)
	if err != nil {
		return err
	}
	upstreamPorts, err := availableLoopbackTCPPorts(channelCount)
	if err != nil {
		return fmt.Errorf("Не удалось выбрать внутренние SOCKS-порты для VP8Channel: %w", err)
	}
	args, env, err := MTSLinkCommandWithPorts(m.Directory, p, upstreamPorts)
	if err != nil {
		return err
	}
	parsed, err := ParseMTSLinkProfile(p.MTSProfile)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.core != nil || m.state.Status == "stopping" {
		return errors.New("Дождитесь завершения текущего подключения.")
	}
	m.session++
	m.profile = p
	m.upstreamPort = upstreamPorts[0]
	m.upstreamPorts = append([]int(nil), upstreamPorts...)
	m.ready = false
	m.internetChecking = false
	m.configIP = ""
	m.configDNS = ""
	m.bypass = nil
	m.secrets = []string{p.MTSProfile, parsed.Key, p.ProxyUser, p.ProxyPassword}
	m.state.Ready = false
	m.state.IP = ""
	m.state.Active = 0
	m.state.Upload = 0
	m.state.Download = 0
	m.core, err = m.launch(args, env, "mtslink", m.session)
	if err != nil {
		return fmt.Errorf("Не удалось запустить MTS Link: %w", err)
	}
	m.set("connecting", "Подключаюсь к комнате МТС Линк…")
	m.log("Запущен olcRTC · MTS Link · VP8Channel · ICE "+p.ICEMode)
	return nil
}

func normalizedMTSNetworkProfile(profile string) string {
	switch profile {
	case "balanced", "performance":
		return profile
	default:
		return "stable"
	}
}

func (m *Manager) helperLocked() {
	if m.helper != nil || !m.ready || m.core == nil || m.state.Status == "stopping" {
		return
	}
	p := m.profile
	if p.Provider == "mtslink" {
		maxStreams, err := strconv.Atoi(p.MaxStreams)
		if err != nil || maxStreams < 1 || maxStreams > 2048 {
			maxStreams = 32
		}
		mode := "mts-proxy"
		systemProxy := p.SystemProxy == "1"
		args := []string{
			filepath.Join(m.Directory, "bin", HelperBinaryName()),
			"--mode", mode,
			"--upstream-socks", func() string {
				ports := m.upstreamPorts
				if len(ports) == 0 && m.upstreamPort != 0 {
					ports = []int{m.upstreamPort}
				}
				endpoints := make([]string, 0, len(ports))
				for _, port := range ports {
					endpoints = append(endpoints, fmt.Sprintf("127.0.0.1:%d", port))
				}
				return strings.Join(endpoints, ",")
			}(),
			"--socks", "127.0.0.1:" + p.SocksPort,
			"--http", "127.0.0.1:" + p.HTTPPort,
			"--max-streams", strconv.Itoa(maxStreams),
			"--network-profile", normalizedMTSNetworkProfile(p.NetworkProfile),
			"--parent-pid", fmt.Sprint(os.Getpid()),
		}
		if p.Tun == "1" {
			mode = "mts-tun"
			args[2] = mode
			systemProxy = false
			proxyHost, _, _ := Address(p.Proxy)
			dns := strings.TrimSpace(p.DNS)
			if dns == "" {
				dns = "8.8.8.8"
			}
			args = append(args, "--bypass-ip", proxyHost, "--dns", dns)
			m.log("MTS Link: включаю системный TUN через локальный SOCKS5; требуется административный запуск.")
		}
		args = append(args, "--system-proxy="+fmt.Sprint(systemProxy))
		helper, err := m.launch(args, os.Environ(), "helper", m.session)
		if err != nil {
			m.log("Не удалось запустить локальные прокси для MTS Link.")
			go m.Stop()
			return
		}
		m.helper = helper
		if p.Tun == "1" {
			m.log("MTS Link готов. Настраиваю системный TUN и маршруты Windows.")
		} else {
			m.log("MTS Link готов. Поднимаю локальные SOCKS5 и HTTP-прокси.")
		}
		return
	}
	if m.configIP == "" {
		return
	}
	dns := strings.TrimSpace(p.DNS)
	if dns == "" { dns = m.configDNS }
	args := []string{filepath.Join(m.Directory, "bin", HelperBinaryName()), "--core", fmt.Sprintf("127.0.0.1:%d", m.port), "--ip", m.configIP, "--dns", dns, "--socks", "127.0.0.1:" + p.SocksPort, "--http", "127.0.0.1:" + p.HTTPPort, "--parent-pid", fmt.Sprint(os.Getpid()), "--system-proxy=" + fmt.Sprint(p.SystemProxy == "1")}
	if p.Tun == "1" {
		bypass := m.bypass
		if p.InternetMode == "proxy" {
			host, _, _ := Address(p.Proxy)
			bypass = []string{host}
		}
		if len(bypass) == 0 {
			return
		}
		args = append(args, "--mode", "tun", "--bypass-ip", strings.Join(bypass, ","))
		if runtime.GOOS == "linux" { args = append(args, "--tun-uds", tunSocketName()) }
	}
	helper, e := m.launch(args, os.Environ(), "helper", m.session)
	if e != nil {
		m.log("Ошибка запуска локального прокси.")
		go m.Stop()
		return
	}
	m.helper = helper
}
func (m *Manager) consume(session uint64, kind, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if session != m.session {
		return
	}
	if kind == "mtslink" && strings.HasPrefix(line, "MTS_READY ") {
		m.ready = true
		m.set("checking", "Соединение с MTS Link установлено. Запускаю локальные прокси…")
		m.helperLocked()
		m.log(line)
		return
	}
	if kind == "mtslink" && strings.HasPrefix(line, "MTS_CHANNELS_READY ") {
		m.set("checking", "Все VP8Channel восстановлены. Проверяю доступ в интернет…")
		m.log(line)
		go m.CheckInternet()
		return
	}
	if kind == "mtslink" && strings.HasPrefix(line, "MTS_RECONNECTING") {
		m.set("recovering", "Комната завершилась или связь потеряна. Повторно подключаюсь…")
		m.log(line)
		return
	}
	if kind == "mtslink" && strings.HasPrefix(line, "MTS_ERROR ") {
		m.log(line)
		return
	}
	if kind == "core" && strings.HasPrefix(line, "TUN_BYPASS:") {
		ip := strings.TrimSpace(strings.TrimPrefix(line, "TUN_BYPASS:"))
		if net.ParseIP(ip) == nil {
			return
		}
		found := false
		for _, value := range m.bypass {
			if value == ip {
				found = true
			}
		}
		if !found {
			m.bypass = append(m.bypass, ip)
			if m.helper != nil && m.profile.Tun == "1" && m.profile.InternetMode == "direct" {
				helper := m.helper
				go helper.send("BYPASS " + ip)
			}
		}
		m.helperLocked()
		return
	}
	if strings.HasPrefix(line, "__CSQTT_EVENT__|") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			return
		}
		var payload struct {
			Config  string `json:"config"`
			Active  int    `json:"active"`
			Up      uint64 `json:"bytes_up"`
			Down    uint64 `json:"bytes_down"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(parts[2]), &payload) != nil {
			return
		}
		switch parts[1] {
		case "CONFIG":
			fields := strings.Split(payload.Config, ":")
			if len(fields) < 3 || fields[0] != "TUNCONF" || net.ParseIP(fields[1]) == nil {
				m.log("Ошибка конфигурации сервера.")
				go m.Stop()
				return
			}
			if m.configIP != "" && (m.configIP != fields[1] || m.configDNS != fields[2]) {
				m.log("Сервер изменил IP/DNS. Переподключитесь.")
				go m.Stop()
				return
			}
			m.configIP, m.configDNS = fields[1], fields[2]
		case "READY":
			m.ready = true
		case "STATS":
			m.state.Active = payload.Active
			m.state.Upload = payload.Up
			m.state.Download = payload.Down
			m.state.Revision++
		case "ACTIVE_ZERO", "SERVER_RESTART", "NETWORK_SUSPECT":
			m.set("recovering", "Восстанавливаю связь с сервером…")
		case "ERROR":
			m.log(payload.Message)
		}
		m.helperLocked()
		return
	}
	if kind == "helper" && strings.HasPrefix(line, "MTS_STATS ") {
		var active, streamsActive, streamsLimit, streamsCeiling, streamsWaiting int
		var upload, download uint64
		var uploadKbps, downloadKbps float64
		if n, err := fmt.Sscanf(line,
			"MTS_STATS active=%d upload=%d download=%d upload_kbps=%f download_kbps=%f streams_active=%d streams_limit=%d streams_ceiling=%d streams_waiting=%d",
			&active, &upload, &download, &uploadKbps, &downloadKbps,
			&streamsActive, &streamsLimit, &streamsCeiling, &streamsWaiting); err == nil && n == 9 {
			m.state.Active = active
			m.state.Upload = upload
			m.state.Download = download
			m.state.UploadKbps = uploadKbps
			m.state.DownloadKbps = downloadKbps
			m.state.StreamsActive = streamsActive
			m.state.StreamsLimit = streamsLimit
			m.state.StreamsCeiling = streamsCeiling
			m.state.StreamsWaiting = streamsWaiting
			m.state.Revision++
		} else if _, err := fmt.Sscanf(line, "MTS_STATS active=%d upload=%d download=%d", &active, &upload, &download); err == nil {
			// Compatibility with an older helper binary that only reports
			// cumulative bytes.
			m.state.Active = active
			m.state.Upload = upload
			m.state.Download = download
			m.state.Revision++
		}
		return
	}
	if kind == "helper" && (strings.HasPrefix(line, "PROXY_READY") || strings.HasPrefix(line, "MTS_PROXY_READY") || strings.HasPrefix(line, "MTS_TUN_READY")) {
		m.state.Ready = true
		m.set("checking", "Проверяю доступ в интернет…")
		go m.CheckInternet()
	}
	if strings.HasPrefix(line, "SYSTEM_PROXY_ERROR") {
		m.state.Message = "Не удалось изменить системный прокси. Откройте журнал."
	}
	m.log(line)
}
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopDone != nil {
		m.mu.Unlock()
		return
	}
	if m.core == nil && m.helper == nil {
		m.mu.Unlock()
		return
	}
	done := make(chan struct{})
	m.stopDone = done
	m.session++
	core, helper := m.core, m.helper
	tun := m.profile.Tun == "1"
	csqttTun := m.profile.Provider != "mtslink" && tun
	mtsTun := m.profile.Provider == "mtslink" && tun
	m.core = nil
	m.helper = nil
	m.state.Ready = false
	m.set("stopping", "Восстанавливаю настройки сети…")
	m.mu.Unlock()
	go func() {
		defer close(done)
		for _, p := range []*process{helper, core} {
			if p == nil {
				continue
			}
			go p.send("STOP")
		}
		for _, p := range []*process{helper, core} {
			if p == nil {
				continue
			}
			timeout := 3 * time.Second
			if p == helper && tun {
				timeout = 20 * time.Second
			}
			select {
			case <-p.done:
			case <-time.After(timeout):
				p.cmd.Process.Kill()
				<-p.done
			}
		}
		m.Recover(csqttTun, mtsTun)
		m.mu.Lock()
		m.state.Active = 0
		m.state.Ready = false
		m.set("offline", "Отключено")
		m.stopDone = nil
		m.mu.Unlock()
	}()
}
func (m *Manager) Close() {
	m.cancel()
	m.Stop()
	m.mu.Lock()
	done := m.stopDone
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}
func (m *Manager) Recover(csqttTun, mtsTun bool) {
	flags := []string{"--recover-proxy"}
	if csqttTun {
		flags = append(flags, "--recover-tun")
	}
	if mtsTun {
		flags = append(flags, "--recover-mts-tun")
	}
	for _, flag := range flags {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, filepath.Join(m.Directory, "bin", HelperBinaryName()), flag)
		hidden(cmd)
		cmd.Run()
		cancel()
	}
}
func (m *Manager) SetSystemProxy(enabled bool) {
	m.mu.Lock()
	helper := m.helper
	m.mu.Unlock()
	if helper != nil {
		command := "SYSTEM_PROXY_OFF"
		if enabled {
			command = "SYSTEM_PROXY_ON"
		}
		go helper.send(command)
	}
}
func (m *Manager) CheckInternet() {
	m.mu.Lock()
	if !m.state.Ready || m.internetChecking {
		m.mu.Unlock()
		return
	}
	p, session := m.profile, m.session
	m.internetChecking = true
	m.set("checking", "Проверяю доступ в интернет…")
	m.mu.Unlock()
	ip, e := CheckInternet(m.ctx, p)
	m.mu.Lock()
	if session == m.session {
		m.internetChecking = false
		if e != nil {
			m.set("unconfirmed", e.Error())
		} else {
			m.state.IP = ip
			m.set("online", "Интернет через MTS Link работает")
		}
	}
	m.mu.Unlock()
	if e == nil {
		m.CheckUpdates(p)
	}
}
func (m *Manager) CheckUpdates(profile Profile) {
	m.mu.Lock()
	if m.state.UpdateChecking {
		m.mu.Unlock()
		return
	}
	m.state.UpdateChecking = true
	local := m.state.Ready
	if local {
		profile = m.profile
	}
	m.state.Revision++
	m.mu.Unlock()
	go func() {
		update, e := FetchUpdate(m.ctx, profile, local, m.Version)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.state.UpdateChecking = false
		m.state.Revision++
		if e != nil {
			m.state.UpdateMessage = e.Error()
		} else if update != nil {
			m.state.Update = update
			m.state.UpdateMessage = "Доступна версия v" + update.Version
		} else {
			m.state.UpdateMessage = "Установлена актуальная версия"
		}
	}()
}
