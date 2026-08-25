package syncer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sync"
	"time"

	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/csi/service/logger"
)

const (
	DefaultDumpDir           = "/var/lib/csi/memory-profiles"
	DefaultCheckInterval     = 30 * time.Second
	DefaultMemoryThreshold   = 90
	DefaultGrowthThreshold   = 5
	DefaultMaxProfiles       = 10
	DefaultCooldown          = time.Minute
)

type Option func(*MemoryProfiler)

func WithDumpDir(dir string) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.dumpDir = dir
	}
}

func WithCheckInterval(interval time.Duration) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.checkInterval = interval
	}
}

func WithMemoryThreshold(pct int) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.memoryThreshold = pct
	}
}

func WithGrowthThreshold(pct int) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.growthThreshold = pct
	}
}

func WithMaxProfiles(max int) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.maxProfiles = max
	}
}

func WithCooldown(duration time.Duration) Option {
	return func(mp *MemoryProfiler) {
		mp.opts.cooldown = duration
	}
}

type profileOptions struct {
	dumpDir           string
	checkInterval     time.Duration
	memoryThreshold   int
	growthThreshold   int
	maxProfiles       int
	cooldown          time.Duration
}

type MemoryProfiler struct {
	opts      profileOptions
	mu        sync.RWMutex
	state     *profileState
	stopCh   chan struct{}
	wg        sync.WaitGroup
	running   bool
}

type profileState struct {
	lastProfileTime time.Time
	lastHeapAlloc   uint64
	containerLimit  uint64
	mutex           sync.Mutex
}

func NewMemoryProfiler(opts ...Option) *MemoryProfiler {
	mp := &MemoryProfiler{
		opts: profileOptions{
			dumpDir:         DefaultDumpDir,
			checkInterval:   DefaultCheckInterval,
			memoryThreshold: DefaultMemoryThreshold,
			growthThreshold: DefaultGrowthThreshold,
			maxProfiles:     DefaultMaxProfiles,
			cooldown:        DefaultCooldown,
		},
		state:   &profileState{},
		stopCh: make(chan struct{}),
	}

	for _, opt := range opts {
		opt(mp)
	}

	mp.state.containerLimit = getContainerMemoryLimit()
	return mp
}

func (mp *MemoryProfiler) Start(ctx context.Context) error {
	log := logger.GetLogger(ctx)

	mp.mu.Lock()
	if mp.running {
		mp.mu.Unlock()
		return fmt.Errorf("profiler already running")
	}
	mp.running = true
	mp.mu.Unlock()

	if mp.state.containerLimit == 0 {
		log.Warnf("memory_profiler: container memory limit not detected, profiling disabled")
		return nil
	}

	if err := os.MkdirAll(mp.opts.dumpDir, 0755); err != nil {
		log.Warnf("memory_profiler: failed to create dump directory %s: %v", mp.opts.dumpDir, err)
		return err
	}

	mp.wg.Add(1)
	go mp.monitorLoop(ctx)

	log.Infof("memory_profiler: started (limit=%d MB, mem_threshold=%d%%, growth_threshold=%d%%, "+
		"interval=%s, cooldown=%s, dir=%s)",
		mp.state.containerLimit/1024/1024,
		mp.opts.memoryThreshold,
		mp.opts.growthThreshold,
		mp.opts.checkInterval,
		mp.opts.cooldown,
		mp.opts.dumpDir)

	return nil
}

func (mp *MemoryProfiler) Stop(ctx context.Context) {
	log := logger.GetLogger(ctx)

	mp.mu.Lock()
	if !mp.running {
		mp.mu.Unlock()
		return
	}
	mp.running = false
	mp.mu.Unlock()

	close(mp.stopCh)
	mp.wg.Wait()
	log.Infof("memory_profiler: stopped")
}

func (mp *MemoryProfiler) monitorLoop(ctx context.Context) {
	defer mp.wg.Done()
	log := logger.GetLogger(ctx)

	ticker := time.NewTicker(mp.opts.checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-mp.stopCh:
			return
		case <-ticker.C:
			mp.check(ctx, log)
		}
	}
}

func (mp *MemoryProfiler) check(ctx context.Context, log interface{}) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	mp.state.mutex.Lock()
	defer mp.state.mutex.Unlock()

	logFunc := log // Will be used via logger.GetLogger if needed
	_ = logFunc

	currentAlloc := m.Alloc
	currentHeapAlloc := m.HeapAlloc

	thresholdBytes := (uint64(mp.opts.memoryThreshold) * mp.state.containerLimit) / 100

	timeToProfile := false
	reason := ""

	if currentAlloc > thresholdBytes && mp.timeToDump() {
		timeToProfile = true
		reason = fmt.Sprintf("mem_threshold_%.0f%%",
			float64(currentAlloc)*100/float64(mp.state.containerLimit))
	}

	if mp.state.lastHeapAlloc > 0 && mp.timeToDump() {
		growthBytes := currentHeapAlloc - mp.state.lastHeapAlloc
		growthThresholdBytes := mp.state.lastHeapAlloc * uint64(mp.opts.growthThreshold) / 100

		if growthBytes > growthThresholdBytes {
			timeToProfile = true
			reason = fmt.Sprintf("heap_growth_%d%%",
				growthBytes*100/mp.state.lastHeapAlloc)
		}
	}

	if timeToProfile {
		mp.state.lastProfileTime = time.Now()
		go mp.dumpProfile(ctx, reason)
	}

	mp.state.lastHeapAlloc = currentHeapAlloc
}

func (mp *MemoryProfiler) timeToDump() bool {
	mp.state.mutex.Lock()
	defer mp.state.mutex.Unlock()
	return time.Since(mp.state.lastProfileTime) > mp.opts.cooldown
}

func (mp *MemoryProfiler) dumpProfile(ctx context.Context, reason string) {
	log := logger.GetLogger(ctx)

	profile := &Profile{
		timestamp: time.Now(),
		reason:    reason,
		dumpDir:   mp.opts.dumpDir,
	}

	if err := profile.Dump(); err != nil {
		log.Errorf("memory_profiler: failed to dump profile: %v", err)
		return
	}

	log.Infof("memory_profiler: dumped profile %s (%d KB)",
		profile.Filename(),
		profile.Size()/1024)

	mp.cleanup(ctx, log)
}

func (mp *MemoryProfiler) cleanup(ctx context.Context, log interface{}) {
	logger := logger.GetLogger(ctx)
	entries, err := os.ReadDir(mp.opts.dumpDir)
	if err != nil {
		logger.Warnf("memory_profiler: cleanup failed to read directory: %v", err)
		return
	}

	var profFiles []os.DirEntry
	for _, entry := range entries {
		if !entry.IsDir() && len(entry.Name()) > 5 && entry.Name()[:5] == "heap-" {
			profFiles = append(profFiles, entry)
		}
	}

	if len(profFiles) > mp.opts.maxProfiles {
		for i := 0; i < len(profFiles)-mp.opts.maxProfiles; i++ {
			oldPath := filepath.Join(mp.opts.dumpDir, profFiles[i].Name())
			if err := os.Remove(oldPath); err != nil {
				logger.Warnf("memory_profiler: cleanup failed to remove %s: %v", oldPath, err)
			} else {
				logger.Debugf("memory_profiler: cleanup removed old profile %s", profFiles[i].Name())
			}
		}
	}
}

type Profile struct {
	timestamp time.Time
	reason    string
	dumpDir   string
	filename  string
	size      int64
}

func (p *Profile) Dump() error {
	p.filename = filepath.Join(p.dumpDir,
		fmt.Sprintf("heap-%s-%s.prof",
			p.timestamp.Format("20060102-150405"),
			p.reason))

	debug.FreeOSMemory()
	runtime.GC()

	f, err := os.Create(p.filename)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer f.Close()

	if err := pprof.WriteHeapProfile(f); err != nil {
		return fmt.Errorf("failed to write heap profile: %w", err)
	}

	stat, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	p.size = stat.Size()

	return nil
}

func (p *Profile) Filename() string {
	return filepath.Base(p.filename)
}

func (p *Profile) Size() int64 {
	return p.size
}

func getContainerMemoryLimit() uint64 {
	if limit, err := readCgroupV2MemoryLimit(); err == nil && limit > 0 {
		return limit
	}

	if limit, err := readCgroupV1MemoryLimit(); err == nil && limit > 0 {
		return limit
	}

	return 0
}

func readCgroupV2MemoryLimit() (uint64, error) {
	const cgroupMemoryMaxPath = "/sys/fs/cgroup/memory.max"
	data, err := os.ReadFile(cgroupMemoryMaxPath)
	if err != nil {
		return 0, err
	}

	var limit uint64
	_, err = fmt.Sscanf(string(data), "%d", &limit)
	if err != nil {
		return 0, err
	}

	if limit > 1e16 {
		return 0, nil
	}

	return limit, nil
}

func readCgroupV1MemoryLimit() (uint64, error) {
	const cgroupMemoryLimitPath = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	data, err := os.ReadFile(cgroupMemoryLimitPath)
	if err != nil {
		return 0, err
	}

	var limit uint64
	_, err = fmt.Sscanf(string(data), "%d", &limit)
	if err != nil {
		return 0, err
	}

	if limit > 1e16 {
		return 0, nil
	}

	return limit, nil
}
