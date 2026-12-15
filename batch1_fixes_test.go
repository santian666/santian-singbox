package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestBatch1ProxyMapAutoRepairClosesBrokenPortAndNeverLeaksToMain(t *testing.T) {
	realCore := filepath.Join("bin", "sing-box.exe")
	if _, err := os.Stat(realCore); err != nil {
		t.Skip("sing-box binary not present in bin/")
	}

	for _, mode := range []string{"rule", "global"} {
		t.Run(mode, func(t *testing.T) {
			tmpDir := t.TempDir()
			goodNode := Node{
				ID:      "node-good",
				Name:    "Good",
				Type:    "socks",
				Address: "127.0.0.1",
				Port:    1080,
				Outbound: map[string]interface{}{
					"type":        "socks",
					"server":      "127.0.0.1",
					"server_port": 1080,
				},
			}
			badMappedNode := Node{
				ID:      "node-bad-pm",
				Name:    "BadMapped",
				Type:    "vless",
				Address: "example.com",
				Port:    443,
				Outbound: map[string]interface{}{
					"type":        "vless",
					"server":      "example.com",
					"server_port": 443,
					"uuid":        "11111111-1111-1111-1111-111111111111",
					"tls": map[string]interface{}{
						"enabled":     true,
						"server_name": "example.com",
					},
				},
			}
			state := PersistState{
				Nodes:      []Node{goodNode, badMappedNode},
				SelectedID: goodNode.ID,
				Settings: Settings{
					Mode:              mode,
					MixedPort:         20808,
					ProxyMap:          true,
					ProxyMapStartPort: 52001,
					RuleSource:        ruleSourceBuiltin,
				},
			}
			cfg, err := buildSingBoxConfig(state, goodNode, filepath.Join(tmpDir, "cache.db"), false, defaultAutoDNSPlan())
			if err != nil {
				t.Fatalf("buildSingBoxConfig: %v", err)
			}

			// Corrupt both node-bad-pm (main selector entry) and proxy-map-out-2 (mapped port 52002)
			badPMTag := proxyMapOutboundTag(1) // proxy-map-out-2 -> port 52002
			badInTag := proxyMapInboundTag(1)  // proxy-map-in-2
			for _, ob := range cfg["outbounds"].([]map[string]interface{}) {
				if ob["tag"] == badPMTag || ob["tag"] == badMappedNode.ID {
					ob["tls"].(map[string]interface{})["ech"] = map[string]interface{}{
						"enabled": true,
						"config":  []string{"-----BEGIN CERTIFICATE-----", "broken", "-----END CERTIFICATE-----"},
					}
				}
			}

			cfgPath := filepath.Join(tmpDir, "sing-box.json")
			raw, _ := json.MarshalIndent(cfg, "", "  ")
			if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
				t.Fatal(err)
			}

			absCore, _ := filepath.Abs(realCore)
			mgr := NewSingBoxManager(tmpDir, absCore, cfgPath, filepath.Join(tmpDir, "cache.db"), nil)
			mgr.proxyMapStartPort = 52001
			mgr.proxyMapPortCount = 2

			checkErr := mgr.checkConfig()
			if checkErr == nil {
				t.Fatal("expected corrupted ProxyMap config to fail checkConfig")
			}

			repaired, repairErr := mgr.tryAutoRepairOutboundConfig(checkErr, goodNode)
			if !repaired || repairErr != nil {
				t.Fatalf("tryAutoRepairOutboundConfig failed: repaired=%v err=%v", repaired, repairErr)
			}
			if err := mgr.checkConfig(); err != nil {
				t.Fatalf("repaired config failed checkConfig: %v", err)
			}
			if err := mgr.ValidateRuntimeSettings(state.Settings); err != nil {
				t.Fatalf("ValidateRuntimeSettings failed after repair in %s mode: %v", mode, err)
			}

			repairedCfg, err := mgr.readRuntimeConfig()
			if err != nil {
				t.Fatal(err)
			}
			for _, ib := range repairedCfg["inbounds"].([]interface{}) {
				if ibMap, ok := ib.(map[string]interface{}); ok && stringFromAny(ibMap["tag"]) == badInTag {
					t.Fatalf("broken mapped inbound %s must be removed so port 52002 never falls back to main proxy", badInTag)
				}
			}
			activePorts := mgr.activeProxyMapPortsLocked()
			if len(activePorts) != 1 || activePorts[0] != 52001 {
				t.Fatalf("expected only healthy mapped port [52001] to remain active, got %v", activePorts)
			}
		})
	}
}

func TestBatch1StaleCleanupExcludesOwnChildrenAndTransientPIDs(t *testing.T) {
	core := filepath.FromSlash("C:/app/bin/sing-box.exe")
	transientPID := 502
	registerTransientSingBoxPID(transientPID)
	defer unregisterTransientSingBoxPID(transientPID)

	processes := []processInfo{
		{PID: 500, ParentPID: 100, Name: "SanTian-Singbox.exe", Path: filepath.FromSlash("C:/app/SanTian-Singbox.exe")},
		{PID: 501, ParentPID: 500, Name: "sing-box.exe", Path: core},  // own child (e.g. CoreVersion) -> must exclude
		{PID: 502, ParentPID: 999, Name: "sing-box.exe", Path: core},  // registered transient PID -> must exclude
		{PID: 600, ParentPID: 444, Name: "sing-box.exe", Path: core},  // leftover stale core from dead parent -> must select
		{PID: 700, ParentPID: 444, Name: "sing-box.exe", Path: filepath.FromSlash("C:/other/bin/sing-box.exe")},
	}

	got := staleSingBoxPIDsFromProcesses(core, processes, 500, isTransientSingBoxPID)
	if len(got) != 1 || got[0] != 600 {
		t.Fatalf("expected only true stale PID [600], got %v", got)
	}

	// Foreign directory with renamed live parent process in same install folder must NOT be treated as orphaned
	foreignInstall := filepath.FromSlash("D:/SanTianCopy")
	foreignCore := filepath.Join(foreignInstall, "bin", "sing-box.exe")
	foreignProcs := []processInfo{
		{PID: 800, ParentPID: 1, Name: "SanTian-Singbox-2.exe", Path: filepath.Join(foreignInstall, "SanTian-Singbox-2.exe")},
		{PID: 801, ParentPID: 800, Name: "sing-box.exe", Path: foreignCore},
	}
	isSanTian := func(dir string) bool {
		return normalizeAppProxyPath(dir) == normalizeAppProxyPath(foreignInstall)
	}
	if orphans := orphanedForeignSanTianCores(core, foreignProcs, isSanTian); len(orphans) != 0 {
		t.Fatalf("expected live renamed parent in same install dir not to be flagged as orphan, got %+v", orphans)
	}
}

func TestBatch1CoreVersionAndCleanupStaleNoRace(t *testing.T) {
	realCore := filepath.Join("bin", "sing-box.exe")
	if _, err := os.Stat(realCore); err != nil {
		t.Skip("sing-box binary not present in bin/")
	}
	tmpDir := t.TempDir()
	isolatedCore := filepath.Join(tmpDir, "bin", "sing-box.exe")
	if err := os.MkdirAll(filepath.Dir(isolatedCore), 0755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(realCore, isolatedCore); err != nil {
		t.Fatalf("copy isolated sing-box.exe: %v", err)
	}
	mgr := NewSingBoxManager(tmpDir, isolatedCore, filepath.Join(tmpDir, "sing-box.json"), filepath.Join(tmpDir, "cache.db"), nil)

	var wg sync.WaitGroup
	versions := make([]string, 8)
	cleanupErrs := make([]error, 4)

	for i := 0; i < 8; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.resetCoreVersionCache()
			versions[idx] = mgr.CoreVersion()
		}()
	}
	for i := 0; i < 4; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			cleanupErrs[idx] = mgr.CleanupStale()
		}()
	}
	wg.Wait()

	for i, err := range cleanupErrs {
		if err != nil {
			t.Fatalf("CleanupStale[%d] raced with CoreVersion and failed: %v", i, err)
		}
	}
	for i, v := range versions {
		if v == "" || v == "未知" || v == "未安装" {
			t.Fatalf("CoreVersion[%d] failed during concurrent CleanupStale: %q", i, v)
		}
	}
}
