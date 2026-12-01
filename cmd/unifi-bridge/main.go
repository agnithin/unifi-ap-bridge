package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agnithin/unifi-ap-bridge/pkg/inform"
	"github.com/agnithin/unifi-ap-bridge/pkg/models"
	"github.com/agnithin/unifi-ap-bridge/pkg/telemetry"
	"github.com/agnithin/unifi-ap-bridge/providers"
	"github.com/agnithin/unifi-ap-bridge/providers/broadcom"
	"github.com/agnithin/unifi-ap-bridge/providers/profile"
)

var (
	version   = "1.2.17"
	commit    = "none"
	buildDate = "unknown"
)

type Config struct {
	ControllerResponseCaptureCount int               `json:"controller_response_capture_count,omitempty"`
	ControllerRebootEnabled        bool              `json:"controller_reboot_enabled,omitempty"`
	CompactRadioNames              bool              `json:"compact_radio_names,omitempty"`
	WlanMappingURL                 string            `json:"wlan_mapping_url,omitempty"`
	WlanMappingFile                string            `json:"wlan_mapping_file,omitempty"`
	SyslogPath                     string            `json:"syslog_path,omitempty"`
	FastRoamingEnabled             *bool             `json:"fast_roaming_enabled,omitempty"`
	Enabled                        bool              `json:"enabled"`
	AutoGateway                    bool              `json:"auto_gateway"`
	ControllerURL                  string            `json:"controller_url"`
	IntervalSec                    int               `json:"interval_sec"`
	Model                          string            `json:"model"`
	StatePath                      string            `json:"state_path"`
	Branch                         string            `json:"branch,omitempty"`
	UplinkMAC                      string            `json:"uplink_mac,omitempty"`
	UplinkRemotePort               int               `json:"uplink_remote_port,omitempty"`
	WlanMapping                    map[string]string `json:"wlan_mapping"`
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{
		Enabled:       true,
		ControllerURL: "",
		IntervalSec:   10,
		Model:         "U6M",
		StatePath:     "/jffs/addons/unifi-bridge/state.json",
		Branch:        "main",
		WlanMapping:   make(map[string]string),
	}

	if path == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("invalid config json: %w", err)
	}
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	if cfg.IntervalSec <= 0 {
		cfg.IntervalSec = 10
	}
	if cfg.ControllerResponseCaptureCount < 0 || cfg.ControllerResponseCaptureCount > maxControllerResponseCaptures {
		return nil, fmt.Errorf("controller_response_capture_count must be between 0 and %d", maxControllerResponseCaptures)
	}
	if cfg.SyslogPath == "" {
		cfg.SyslogPath = "/tmp/syslog.log"
	}
	if cfg.FastRoamingEnabled == nil {
		enabled := true
		cfg.FastRoamingEnabled = &enabled
	}
	return cfg, nil
}

var (
	recentLogs []string
	logMu      sync.Mutex
)

func logEvent(format string, v ...any) string {
	msg := fmt.Sprintf(format, v...)
	log.Println(msg)
	logMu.Lock()
	defer logMu.Unlock()
	entry := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	recentLogs = append(recentLogs, entry)
	if len(recentLogs) > 20 {
		recentLogs = recentLogs[len(recentLogs)-20:]
	}
	return msg
}

func updateWebUIStatus(host *providers.HostInfo, modelProfile models.ModelProfile, cfg *Config, stateMgr *inform.StateManager, totalStations int, radioStats []telemetry.RadioStat, ports []telemetry.Port, sysStats *telemetry.SystemStats, health *exchangeHealth, exchangeErr error, sampleFresh bool, sampleCompletedAt time.Time, sampleErrors map[string]string) {
	statusDir := "/tmp/var/wwwext/unifi-bridge"

	sta2G := 0
	sta5G := 0
	cuTotal2G := 0
	cuTotal5G := 0
	for _, rs := range radioStats {
		if rs.Channel <= 14 {
			sta2G += rs.NumSta
			cuTotal2G = rs.CuTotal
		} else {
			sta5G += rs.NumSta
			if rs.CuTotal > cuTotal5G {
				cuTotal5G = rs.CuTotal
			}
		}
	}

	lastStatus := fmt.Sprintf("Active (%s)", stateMgr.GetMode())
	if exchangeErr != nil {
		lastStatus = fmt.Sprintf("Error: %v", exchangeErr)
	}

	logMu.Lock()
	logsCopy := make([]string, len(recentLogs))
	copy(logsCopy, recentLogs)
	logMu.Unlock()

	statusObj := map[string]any{
		"running":                   true,
		"enabled":                   cfg.Enabled,
		"version":                   version,
		"branch":                    cfg.Branch,
		"pid":                       os.Getpid(),
		"hostname":                  host.Hostname,
		"mac":                       host.MAC,
		"ip":                        host.IP,
		"model":                     modelProfile.DisplayName,
		"model_code":                modelProfile.ModelCode,
		"compact_radio_names":       cfg.CompactRadioNames,
		"firmware":                  modelProfile.Firmware,
		"controller_url":            cfg.ControllerURL,
		"auto_gateway":              cfg.AutoGateway,
		"interval_sec":              cfg.IntervalSec,
		"adopted":                   stateMgr.IsAdopted(),
		"mode":                      string(stateMgr.GetMode()),
		"uptime":                    host.Uptime,
		"last_heartbeat":            health.lastSuccessString(),
		"last_successful_inform":    health.lastSuccessString(),
		"last_successful_inform_at": unixOrZero(health.LastSuccess),
		"last_inform_error":         health.LastInformError,
		"full_sample_updated_at":    unixOrZero(health.LastFullSample),
		"performance":               health.Performance,
		"last_attempt":              health.LastAttempt.Format("2006-01-02 15:04:05"),
		"controller_commands": map[string]any{
			"reboot_enabled":   cfg.ControllerRebootEnabled,
			"last_observation": health.CommandObservation,
			"last_result":      health.CommandResult,
			"observed_at":      health.CommandObservedAt,
		},
		"status_updated_at":  time.Now().Unix(),
		"sample_fresh":       sampleFresh,
		"sample_updated_at":  sampleCompletedAt.Unix(),
		"pending_state_save": health.PendingStateSave,
		"state_save_error":   health.StateSaveError,
		"sample_age_sec": func() int64 {
			if sampleCompletedAt.IsZero() {
				return -1
			}
			return int64(time.Since(sampleCompletedAt).Seconds())
		}(),
		"sample_stage_errors": sampleErrors,
		"commit":              commit,
		"build_date":          buildDate,
		"last_status":         lastStatus,
		"total_stations":      totalStations,
		"stations_2g":         sta2G,
		"stations_5g":         sta5G,
		"cu_total_2g":         cuTotal2G,
		"cu_total_5g":         cuTotal5G,
		"radio_stats":         radioStats,
		"station_events":      health.StationEvents,
		"station_event_scope": "AP-local real-time event-driven and sampled transitions",
		"fast_roaming":        cfg.FastRoamingEnabled != nil && *cfg.FastRoamingEnabled,
		"passive_rf_trends":   health.RFTrends,
		"wlan_mapping": map[string]any{
			"file_enabled": cfg.WlanMappingFile != "",
			"entries":      health.WLANMappingEntries,
			"last_error":   health.WLANMappingStatus,
		},
		"ports":        ports,
		"system_stats": sysStats,
		"recent_logs":  logsCopy,
	}

	raw, err := json.MarshalIndent(statusObj, "", "  ")
	if err != nil {
		reportStatusWriteFailure("marshal status", err)
		return
	}

	jsContent := fmt.Sprintf("window.unifiBridgeStatus = %s;\n", string(raw))
	if err := writeStatusFile(statusDir, []byte(jsContent), osStatusFileOps); err != nil {
		reportStatusWriteFailure("publish status", err)
	}
}

func main() {
	doctorFlag := flag.Bool("doctor", false, "Print read-only local bridge diagnostics")
	refreshMappingFlag := flag.Bool("refresh-wlan-mapping", false, "Refresh and validate the configured WLAN mapping file")
	clearAdoptionFlag := flag.Bool("clear-adoption", false, "Clear adoption generations while startup owns the lifecycle lock")
	enabledStatusFlag := flag.Bool("is-enabled", false, "Exit 0 when enabled, 3 when disabled; no hardware access")
	applySettingsFlag := flag.Bool("apply-settings", false, "Merge settings from stdin without starting telemetry")
	syncSettingsFlag := flag.Bool("sync-settings", false, "Merge shared settings from stdin while preserving node-local configuration")
	settingsFormat := flag.String("settings-format", "json", "Settings input: json or custom")
	requestIDFlag := flag.String("request-id", "", "Expected WebUI settings request ID")
	gatewayFlag := flag.String("gateway", "", "Gateway IP for automatic controller discovery")
	configPath := flag.String("config", "", "Path to configuration file")
	controllerFlag := flag.String("controller", "", "UniFi controller inform URL")
	intervalFlag := flag.Int("interval", 0, "Heartbeat interval in seconds")
	modelFlag := flag.String("model", "", "Emulated UniFi AP model (U6IW, U6M, U6P, U6L)")
	stateFlag := flag.String("state", "", "Path to persistent state file")
	onceFlag := flag.Bool("once", false, "Execute single inform exchange and exit")
	profileFlag := flag.String("profile", "", "Path to synthetic profile JSON for simulation/testing")
	wlanMapFlag := flag.String("wlan-map", "", "JSON mapping of SSID to 24-hex WLAN ObjectId")
	rfScanInterface := flag.String("rf-scan-interface", "", "Run one manual passive RF scan on this wireless interface")
	rfScanChannels := flag.String("rf-scan-channels", "", "Explicit comma-separated channels for the manual passive scan")
	rfScanAllowed := flag.Bool("allow-disruptive-rf-scan", false, "Explicitly allow a serving-radio scan that may interrupt clients")
	packetCaptureClient := flag.String("packet-capture-client", "", "Capture bounded Ethernet frames for this exact client MAC on bridge")
	packetCaptureInterface := flag.String("packet-capture-interface", "br0", "Capture interface (e.g. br0, br20, eth4, wl0.1)")
	packetCaptureSeconds := flag.Int("packet-capture-seconds", 5, "Packet capture duration (maximum 10 seconds)")
	packetCapturePackets := flag.Int("packet-capture-packets", 100, "Maximum matching packets (maximum 100)")
	packetCaptureSnapLen := flag.Int("packet-capture-snaplen", 128, "Maximum bytes per packet (maximum 128)")
	packetCaptureAllowed := flag.Bool("allow-packet-capture", false, "Explicitly allow a short private LAN packet capture")

	dumpFlag := flag.Bool("dump", false, "Dump rendered inform JSON payload to stdout")
	extractJSONFlag := flag.String("extract-json", "", "Extract a JSON field from stdin and print to stdout")
	versionFlag := flag.Bool("version", false, "Print version information and exit")
	flag.BoolVar(versionFlag, "v", false, "Print version information and exit (shorthand)")
	flag.Parse()

	if *versionFlag {
		fmt.Printf("unifi-bridge %s (commit: %s, built: %s)\n", version, commit, buildDate)
		return
	}

	if *extractJSONFlag != "" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(1)
		}
		str := strings.TrimSpace(string(data))
		if idx := strings.IndexByte(str, '{'); idx >= 0 {
			str = str[idx:]
		}
		if idx := strings.LastIndexByte(str, '}'); idx >= 0 {
			str = str[:idx+1]
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(str), &obj); err != nil {
			os.Exit(1)
		}
		raw, ok := obj[*extractJSONFlag]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			os.Exit(2)
		}
		os.Stdout.Write(raw)
		os.Stdout.WriteString("\n")
		return
	}

	packetCaptureRequested := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "packet-capture-client", "packet-capture-interface", "packet-capture-seconds", "packet-capture-packets", "packet-capture-snaplen", "allow-packet-capture":
			packetCaptureRequested = true
		}
	})
	if packetCaptureRequested {
		if *applySettingsFlag || *syncSettingsFlag || *onceFlag || *dumpFlag || *rfScanInterface != "" || *rfScanChannels != "" || *rfScanAllowed {
			log.Fatal("LAN packet capture cannot be combined with daemon, settings or RF-scan actions")
		}
		if *packetCaptureClient == "" {
			log.Fatal("-packet-capture-client is required")
		}
		if *packetCaptureSeconds < 1 || *packetCaptureSeconds > 10 {
			log.Fatal("-packet-capture-seconds must be between 1 and 10")
		}
		path, err := runPacketCaptureCLI(*packetCaptureInterface, *packetCaptureClient, time.Duration(*packetCaptureSeconds)*time.Second, *packetCapturePackets, *packetCaptureSnapLen, *packetCaptureAllowed, nil)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("packet_capture_result=%s\n", path)
		return
	}

	if *rfScanInterface != "" || *rfScanChannels != "" || *rfScanAllowed {
		if *applySettingsFlag || *syncSettingsFlag || *onceFlag || *dumpFlag {
			log.Fatal("RF scanning cannot be combined with daemon/settings actions")
		}
		path, err := runPassiveScanCLI(*rfScanInterface, *rfScanChannels, *rfScanAllowed, os.TempDir(), nil)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("rf_scan_result=%s freshness=unknown\n", path)
		return
	}

	if *applySettingsFlag || *syncSettingsFlag {
		if *configPath == "" {
			log.Fatal("-config is required for settings")
		}
		if *applySettingsFlag && *syncSettingsFlag {
			log.Fatal("-apply-settings and -sync-settings cannot be combined")
		}
		var err error
		settingsChanged := false
		if *syncSettingsFlag {
			err = mergeSharedSettings(*configPath, os.Stdin, *gatewayFlag)
		} else {
			err = mergeSettingsOutcome(*configPath, os.Stdin, *settingsFormat, *gatewayFlag, &settingsChanged, *requestIDFlag)
		}
		if err != nil {
			log.Fatal(err)
		}
		if *applySettingsFlag {
			if settingsChanged {
				fmt.Println("SETTINGS_CHANGED=1")
			} else {
				fmt.Println("SETTINGS_CHANGED=0")
			}
		}
		return
	}

	log.SetOutput(&boundedLogWriter{file: os.Stderr, maxBytes: 1024 * 1024})

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("error loading config: %v", err)
	}

	if *doctorFlag {
		if err := printDoctor(cfg, "/tmp/var/wwwext/unifi-bridge", *configPath); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *refreshMappingFlag {
		if cfg.Enabled && cfg.WlanMappingURL != "" && cfg.WlanMappingFile != "" {
			if err := telemetry.RefreshWLANMapping(context.Background(), cfg.WlanMappingURL, cfg.WlanMappingFile); err != nil {
				log.Fatal(err)
			}
		}
		return
	}
	if *clearAdoptionFlag {
		if err := clearAdoptionUnderLock(cfg.StatePath); err != nil {
			log.Fatal(err)
		}
		return
	}

	if *enabledStatusFlag {
		if !cfg.Enabled {
			os.Exit(3)
		}
		return
	}
	if !cfg.Enabled {
		if err := publishDisabledStatus("/tmp/var/wwwext/unifi-bridge", cfg); err != nil {
			reportStatusWriteFailure("publish disabled status", err)
		}
		log.Print("Bridge disabled in configuration")
		return
	}

	if *controllerFlag != "" {
		cfg.ControllerURL = *controllerFlag
	}
	if *intervalFlag > 0 {
		cfg.IntervalSec = *intervalFlag
	}
	if *modelFlag != "" {
		cfg.Model = *modelFlag
	}
	if *stateFlag != "" {
		cfg.StatePath = *stateFlag
	}
	if *wlanMapFlag != "" {
		var mapping map[string]string
		if err := json.Unmarshal([]byte(*wlanMapFlag), &mapping); err == nil {
			cfg.WlanMapping = mapping
		}
	}

	modelProfile := models.GetProfile(cfg.Model)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var provider providers.ContextTelemetryProvider
	if *profileFlag != "" {
		p, err := profile.NewProfileProvider(*profileFlag)
		if err != nil {
			log.Fatalf("failed to load profile: %v", err)
		}
		provider = p
	} else {
		provider = broadcom.NewAsusProviderWithOptions(nil, broadcom.AsusProviderOptions{
			CompactRadioNames: cfg.CompactRadioNames,
			ExpectedUplinkMAC: cfg.UplinkMAC,
		})
	}

	startupCtx, startupCancel := context.WithTimeout(ctx, 8*time.Second)
	host, err := provider.GetHostInfoContext(startupCtx)
	startupCancel()
	if err != nil {
		log.Fatalf("failed to query host info: %v", err)
	}

	stateMgr, err := inform.NewStateManager(cfg.StatePath, host.MAC)
	if err != nil {
		log.Fatalf("failed to initialize state manager: %v", err)
	}

	client := inform.NewInformClient(cfg.ControllerURL, 15*time.Second, "")

	logEvent("[unifi-bridge] Starting AP bridge for %s (%s, IP: %s)", host.Hostname, host.MAC, host.IP)
	logEvent("[unifi-bridge] Emulating %s (firmware: %s), reporting to %s",
		modelProfile.DisplayName, modelProfile.Firmware, cfg.ControllerURL)

	interval := time.Duration(cfg.IntervalSec) * time.Second

	health := &exchangeHealth{}
	responseCapture := &controllerResponseCapture{dir: controllerResponseCaptureDir, remaining: cfg.ControllerResponseCaptureCount}
	rebootDispatcher := inform.NewRebootDispatcher(cfg.ControllerRebootEnabled, startPlatformReboot, filepath.Join(filepath.Dir(cfg.StatePath), "controller-command-state.json"))
	locateDispatcher := inform.NewLocateDispatcher(startPlatformLocate)
	kickDispatcher := inform.NewKickDispatcher(startPlatformKick)
	macFilterDispatcher := inform.NewMacFilterDispatcher(startPlatformMacFilter)
	wlanMappingCache := telemetry.NewWLANMappingCache(cfg.WlanMappingFile)
	stationTimeline := telemetry.NewStationTimeline(64, 512)
	rfHistory := telemetry.NewPassiveRFHistory(60, 8)

	fastRoamingTrigger := make(chan time.Time, 1)
	if cfg.FastRoamingEnabled != nil && *cfg.FastRoamingEnabled {
		follower := telemetry.NewSyslogFollower(cfg.SyslogPath, func(ev telemetry.SyslogWirelessEvent) {
			stationTimeline.RecordInstantEvent(ev)
			if ev.Kind == telemetry.EventKindReAssoc || ev.Kind == telemetry.EventKindDisassoc || ev.Kind == telemetry.EventKindAssoc || ev.Kind == telemetry.EventKindRoamastSteer {
				select {
				case fastRoamingTrigger <- time.Now():
				default:
				}
			}
		})
		follower.Start(ctx)
	}
	lastTotalStations := 0
	lastRadioStats := []telemetry.RadioStat(nil)
	lastPorts := []telemetry.Port(nil)
	lastSystemStats := (*telemetry.SystemStats)(nil)
	lastSampleAt := time.Time{}
	lastStageErrors := map[string]string(nil)
	sampleBudget := 8 * time.Second
	if intervalBudget := time.Duration(cfg.IntervalSec) * time.Second; intervalBudget < sampleBudget {
		sampleBudget = intervalBudget
	}
	var lastFullSample *providers.Sample
	runExchange := func(wirelessOnly bool, eventAt time.Time) (exchangeErr error) {
		started := time.Now()
		health.LastAttempt = started
		health.Performance = exchangePerformance{Kind: "full", SampleDeadlineMisses: health.Performance.SampleDeadlineMisses}
		sampleFresh := false

		defer func() {
			health.Performance.TotalMS = time.Since(started).Milliseconds()
			updateWebUIStatus(host, modelProfile, cfg, stateMgr, lastTotalStations, lastRadioStats, lastPorts, lastSystemStats, health, exchangeErr, sampleFresh, lastSampleAt, lastStageErrors)
		}()

		sampleCtx, sampleCancel := context.WithTimeout(ctx, sampleBudget)
		mappings := wlanMappingCache.Mappings()
		for ssid, id := range cfg.WlanMapping {
			if telemetry.ValidLegacyWlanID(id) {
				mappings[ssid] = id
			}
		}
		health.WLANMappingStatus = wlanMappingCache.LastError()
		health.WLANMappingEntries = len(mappings)
		collectStart := time.Now()
		var sample *providers.Sample
		var err error
		fast, supportsFast := provider.(interface {
			CollectWireless(context.Context, map[string]string, *providers.Sample) (*providers.Sample, error)
		})
		if wirelessOnly && supportsFast && lastFullSample != nil && time.Since(lastFullSample.CompletedAt) <= 2*interval {
			health.Performance.Kind = "wireless"
			sample, err = fast.CollectWireless(sampleCtx, mappings, lastFullSample)
		} else {
			sample, err = provider.Collect(sampleCtx, mappings)
			if err == nil {
				// Keep only the reused sections, so a previous full sample
				// does not retain station lists across subsequent refreshes.
				lastFullSample = &providers.Sample{
					Ports: sample.Ports, Ethernet: sample.Ethernet, Uplink: sample.Uplink,
					LLDP: sample.LLDP, System: sample.System, LegacySystem: sample.LegacySystem,
					CompletedAt: sample.CompletedAt, StageErrors: sample.StageErrors,
				}
				health.LastFullSample = sample.CompletedAt
			}
		}
		health.Performance.CollectMS = time.Since(collectStart).Milliseconds()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(sampleCtx.Err(), context.DeadlineExceeded) {
			health.Performance.SampleDeadlineMisses++
		}
		sampleCancel()
		if err != nil {
			return fmt.Errorf("telemetry sample failed: %w", err)
		}
		health.Performance.DriverCommands = sample.DriverCommands
		health.Performance.Stages = sample.StageMS
		sampleFresh = true
		lastSampleAt = sample.CompletedAt
		lastStageErrors = sample.StageErrors
		radios, vaps := sample.Radios, sample.VAPs
		radioStats := sample.RadioStats
		ports, ethTable, uplink := sample.Ports, sample.Ethernet, sample.Uplink
		lldpEntries := sample.LLDP
		systemStats, sysStatsLegacy := sample.System, sample.LegacySystem
		sysStats := systemStats
		if systemStats != nil {
			host.Uptime = systemStats.Uptime
		}

		if uplink != nil {
			applyConfiguredUplinkFallback(uplink, cfg)
		}

		telemetry.AssignRadioStationCounts(radioStats, vaps)
		telemetry.AttachVAPClientSignals(vaps)
		telemetry.AttachRadioDriverStats(radios, radioStats)
		stationSampleComplete := sample.StageErrors == nil || sample.StageErrors["stations"] == ""
		stationTimeline.Observe(vaps, sample.CompletedAt, stationSampleComplete)
		health.StationEvents = stationTimeline.Events()
		_, radioFailed := sample.StageErrors["radio_stats"]
		rfHistory.Observe(sample.CompletedAt, radioStats, !radioFailed)
		health.RFTrends = nil
		for _, name := range rfHistory.Radios() {
			if trend := rfHistory.Trend(name, 3); trend != nil {
				health.RFTrends = append(health.RFTrends, trend)
			}
		}
		totalStations := 0
		for _, v := range vaps {
			totalStations += v.NumSta
		}
		if _, failed := sample.StageErrors["radio_stats"]; !failed {
			lastRadioStats = radioStats
		}
		if _, failed := sample.StageErrors["ports"]; !failed {
			lastPorts = ports
		}
		if _, failed := sample.StageErrors["system"]; !failed {
			lastSystemStats = sysStats
		}
		lastTotalStations = totalStations

		now := time.Now().Unix()
		key := stateMgr.GetKey()
		mode := stateMgr.GetMode()
		adopted := stateMgr.IsAdopted()

		uplinkName := ""
		if uplink != nil {
			uplinkName = uplink.Name
		}
		payload := telemetry.InformPayload{
			MAC:              host.MAC,
			IP:               host.IP,
			Hostname:         host.Hostname,
			Model:            modelProfile.ModelCode,
			Version:          modelProfile.Firmware,
			Default:          !adopted,
			State:            map[bool]int{false: 1, true: 4}[adopted],
			Uptime:           host.Uptime,
			Time:             now,
			InformURL:        cfg.ControllerURL,
			XAuthKey:         fmt.Sprintf("%x", key),
			DefaultKey:       !adopted,
			CfgVersion:       stateMgr.GetCfgVersion(),
			RadioTable:       radios,
			RadioTableStats:  telemetry.RadioStatsForInform(radioStats),
			VAPTable:         vaps,
			EthernetTable:    ethTable,
			InterfaceTable:   telemetry.BuildInterfaceTable(ports, ethTable, uplink),
			PortTable:        ports,
			SwPortTable:      ports,
			Uplink:           uplinkName,
			LLDPTable:        lldpEntries,
			SysStats:         sysStatsLegacy,
			SystemStats:      systemStats,
			FixedAPAvailable: false,
			WifiCaps:         telemetry.DefaultU6IWWifiCaps,
		}

		if modelProfile.ModelCode == "U6IW" {
			payload.FirmwareCaps = telemetry.FirmwareCapSwitchPorts
		}

		if uplink != nil && uplink.UplinkMAC != "" {
			payload.UplinkMAC = uplink.UplinkMAC
			payload.LastUplink = &telemetry.LastUplink{
				PortIdx:          uplink.PortIdx,
				UplinkMAC:        uplink.UplinkMAC,
				UplinkRemotePort: uplink.UplinkRemotePort,
				Type:             "wire",
			}
		}

		if *dumpFlag {
			b, _ := marshalDiagnosticInform(payload)
			fmt.Println(string(b))
		}

		packet, err := inform.PackInform(payload, host.MAC, key, inform.PackOptions{
			Mode:          mode,
			PacketVersion: 1,
			Compressed:    true,
		})
		if err != nil {
			health.LastInformError = "Could not prepare Inform payload"
			return fmt.Errorf("failed to pack inform packet: %w", err)
		}

		postStarted := time.Now()
		respRaw, err := client.Post(ctx, packet)
		health.Performance.InformMS = time.Since(postStarted).Milliseconds()
		isRejected := health.observePost(err)
		if err != nil {
			health.LastInformError = "Controller request failed"
			if adopted && isRejected {
				logEvent("[unifi-bridge] Warning: Controller returned repeated HTTP 401/404 rejections; preserving adoption identity for subsequent retries")
			}
			return err
		}

		respPacket, err := unpackControllerResponse(respRaw, key, host.MAC, adopted)
		if err != nil {
			health.LastInformError = "Controller reply rejected"
			return fmt.Errorf("failed to unpack controller response: %w", err)
		}

		if err := responseCapture.capture(adopted, key, mode, respPacket.Mode, respPacket.Payload["_type"], respPacket.RawJSON); err != nil {
			logEvent("[unifi-bridge] Controller response capture unavailable")
		}

		observation, commandResult := authenticatedControllerCommand(respPacket, key, adopted, rebootDispatcher, locateDispatcher, kickDispatcher, macFilterDispatcher, time.Now())
		if observation != nil {
			health.CommandObservation = observation
			health.CommandResult = commandResult
			health.CommandObservedAt = time.Now().Unix()
			if commandResult != nil {
				logEvent("[unifi-bridge] Controller command %s: %s", commandResult.Action, commandResult.Status)
			}
		}

		changed, err := stateMgr.ApplyControllerResponse(respPacket.Payload)
		if err != nil {
			health.LastInformError = "Controller state reply rejected"
			return fmt.Errorf("failed to apply controller response: %w", err)
		}
		if changed {
			health.PendingStateSave = true
			logEvent("[unifi-bridge] Adoption state updated: adopted=%v, mode=%s",
				stateMgr.IsAdopted(), stateMgr.GetMode())
		}
		if health.PendingStateSave {
			if err := stateMgr.Save(); err != nil {
				health.StateSaveError = err.Error()
				logEvent("[unifi-bridge] Warning: failed to save adoption state (will retry): %v", err)
			} else {
				health.PendingStateSave = false
				health.StateSaveError = ""
				logEvent("[unifi-bridge] Adoption state persisted to disk")
			}
		}

		logHeartbeat := health.recordInformSuccess(time.Now())
		if !eventAt.IsZero() {
			elapsed := health.LastSuccess.Sub(eventAt).Milliseconds()
			health.Performance.RoamToInformMS = &elapsed
		}
		if logHeartbeat {
			respType, _ := respPacket.Payload["_type"].(string)
			logEvent("[unifi-bridge] Heartbeat ok (%s) | stations: %d | mode: %s",
				respType, totalStations, stateMgr.GetMode())
		}

		return nil
	}

	// Run one full sample immediately, then measure the periodic interval
	// from its completion so a slow exchange cannot queue another full exchange.
	exchange := func(wirelessOnly bool, eventAt time.Time) {
		if err := runExchange(wirelessOnly, eventAt); err != nil {
			logEvent("[unifi-bridge] Heartbeat error: %v", err)
		}
	}
	exchange(false, time.Time{})
	if *onceFlag {
		return
	}
	lastExchange := time.Now()
	nextFull := lastExchange.Add(interval)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	var pendingRoam time.Time
	var roamTimer *time.Timer
	var roamDue <-chan time.Time
	defer func() {
		if roamTimer != nil {
			roamTimer.Stop()
		}
	}()
	const roamDebounce = 500 * time.Millisecond
	const minRoamInterval = 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			logEvent("[unifi-bridge] Shutting down daemon gracefully...")
			return
		case <-timer.C:
			if roamTimer != nil {
				roamTimer.Stop()
				roamTimer = nil
				roamDue = nil
			}
			select {
			case eventAt := <-fastRoamingTrigger:
				if pendingRoam.IsZero() {
					pendingRoam = eventAt
				}
			default:
			}
			exchange(false, pendingRoam)
			pendingRoam = time.Time{}
			lastExchange = time.Now()
			nextFull = lastExchange.Add(interval)
			timer.Reset(interval)
		case eventAt := <-fastRoamingTrigger:
			if !pendingRoam.IsZero() {
				continue
			}
			pendingRoam = eventAt
			delay, schedule := roamRefreshDelay(time.Now(), lastExchange, nextFull, roamDebounce, minRoamInterval)
			if schedule {
				roamTimer = time.NewTimer(delay)
				roamDue = roamTimer.C
			}
		case <-roamDue:
			roamDue = nil
			roamTimer = nil
			if time.Until(nextFull) <= minRoamInterval {
				continue
			}
			exchange(true, pendingRoam)
			pendingRoam = time.Time{}
			lastExchange = time.Now()
		}
	}

}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func applyConfiguredUplinkFallback(uplink *telemetry.Uplink, cfg *Config) {
	if uplink == nil || (uplink.LinkKnown && !uplink.Up) {
		return
	}
	if cfg.UplinkMAC != "" && uplink.UplinkMAC == "" {
		if mac, err := net.ParseMAC(cfg.UplinkMAC); err == nil && len(mac) == 6 && mac[0]&1 == 0 && (mac[0]|mac[1]|mac[2]|mac[3]|mac[4]|mac[5]) != 0 {
			uplink.UplinkMAC = mac.String()
			if uplink.UplinkSource == "" {
				uplink.UplinkSource = "configured_topology"
			}
		}
	}
	verifiedLLDP := uplink.UplinkSource == "lldp_uplink" || uplink.UplinkSource == "lldp_uplink_cached"
	if !verifiedLLDP && uplink.UplinkRemotePort <= 0 && cfg.UplinkRemotePort > 0 {
		uplink.UplinkRemotePort = cfg.UplinkRemotePort
		if uplink.UplinkSource == "" {
			uplink.UplinkSource = "configured_topology"
		}
	}
}
