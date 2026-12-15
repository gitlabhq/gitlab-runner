package commands

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kardianos/service"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	labkitsnowplow "gitlab.com/gitlab-org/labkit/v2/events/snowplow"
	"gitlab.com/gitlab-org/labkit/v2/events/snowplow/oidc"
	"gitlab.com/gitlab-org/labkit/v2/fields"

	"gitlab.com/gitlab-org/gitlab-runner/cache"
	"gitlab.com/gitlab-org/gitlab-runner/commands/internal/configfile"
	"gitlab.com/gitlab-org/gitlab-runner/commands/internal/process_state"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/certificate"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/process"
	prometheus_helper "gitlab.com/gitlab-org/gitlab-runner/helpers/prometheus"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/sentry"
	service_helpers "gitlab.com/gitlab-org/gitlab-runner/helpers/service"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/usage_log"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/usage_log/logrotate"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/usage_log/snowplow"
	"gitlab.com/gitlab-org/gitlab-runner/log"
	"gitlab.com/gitlab-org/gitlab-runner/network"
	"gitlab.com/gitlab-org/gitlab-runner/router"
	"gitlab.com/gitlab-org/gitlab-runner/session"
)

const (
	workerSlotOperationStarted = "started"
	workerSlotOperationStopped = "stopped"
)

const (
	workerProcessingFailureOther          = "other"
	workerProcessingFailureNoFreeExecutor = "no_free_executor"
	workerProcessingFailureJobFailure     = "job_failure"
)

// gracefulJobRequestWait bounds how long a graceful shutdown waits for an
// already open job request before cancelling it. It covers the default
// long polling duration of 50 seconds; a response that takes longer is
// given up on so that a slow or unreachable GitLab cannot stall the exit.
const gracefulJobRequestWait = 60 * time.Second

var (
	concurrentDesc = prometheus.NewDesc(
		"gitlab_runner_concurrent",
		"The current value of concurrent setting",
		[]string{"system_id"},
		nil,
	)

	limitDesc = prometheus.NewDesc(
		"gitlab_runner_limit",
		"The current value of concurrent setting",
		[]string{"runner", "runner_name", "system_id"},
		nil,
	)
)

type runAtTask interface {
	cancel()
}

type runAtTimerTask struct {
	timer *time.Timer
}

func (t *runAtTimerTask) cancel() {
	t.timer.Stop()
}

func runAt(t time.Time, f func()) runAtTask {
	timer := time.AfterFunc(time.Until(t), f)
	task := runAtTimerTask{
		timer: timer,
	}
	return &task
}

type RunCommand struct {
	network           common.Network
	executorProviders executors.Providers

	healthHelper healthHelper
	buildsHelper buildsHelper

	configfile *configfile.ConfigFile

	ListenAddress    string `long:"listen-address" env:"LISTEN_ADDRESS" description:"Metrics / pprof server listening address"`
	ConfigFile       string `short:"c" long:"config" env:"CONFIG_FILE" description:"Config file"`
	ServiceName      string `short:"n" long:"service" description:"Use different names for different services"`
	WorkingDirectory string `short:"d" long:"working-directory" description:"Specify custom working directory"`
	User             string `short:"u" long:"user" description:"Use specific user to execute shell scripts"`
	Syslog           bool   `long:"syslog" description:"Log to system service logger" env:"LOG_SYSLOG"`

	// sentry.LogHook is a struct, so accesses are not atomic.  Use the sentryLogHookMutex to ensure
	// mutual exclusion.
	sentryLogHookMutex sync.Mutex
	sentryLogHook      sentry.LogHook

	networkMutex sync.Mutex

	prometheusLogHook prometheus_helper.LogHook

	failuresCollector      *prometheus_helper.FailuresCollector
	apiRequestsCollector   prometheus.Collector
	inputsMetricsCollector *spec.JobInputsMetricsCollector

	prometheusRegistry *prometheus.Registry

	sessionServer *session.Server

	usageLogger atomic.Value // stores usageLoggerHolder

	// abortBuilds is used to abort running builds
	abortBuilds chan os.Signal

	// runInterruptSignal is used to abort current operation (scaling workers, waiting for config)
	runInterruptSignal chan os.Signal

	// reloadSignal is used to trigger forceful config reload
	reloadSignal chan os.Signal

	// stopSignals is to catch a signals notified to process: SIGTERM, SIGQUIT, Interrupt, Kill
	stopSignals chan os.Signal

	// stopSignal is used to preserve the signal that was used to stop the
	// process In case this is SIGQUIT it makes to finish all builds and session
	// server.
	stopSignal os.Signal

	// configReloaded is used to notify that the config has been reloaded
	configReloaded chan int

	// runFinished is used to notify that run() did finish
	runFinished chan bool

	// forcefulShutdown is closed when the forceful shutdown starts, so that
	// open requests for new jobs are cancelled right away instead of being
	// given the graceful shutdown wait.
	forcefulShutdown     chan struct{}
	forcefulShutdownOnce sync.Once

	currentWorkers       int
	reloadConfigInterval time.Duration

	runAt func(time.Time, func()) runAtTask

	runnerWorkerSlots             prometheus.Gauge
	runnerWorkersFeeds            *prometheus.CounterVec
	runnerWorkersFeedFailures     *prometheus.CounterVec
	runnerWorkerSlotOperations    *prometheus.CounterVec
	runnerWorkerProcessingFailure *prometheus.CounterVec

	processStateTracker *process_state.Tracker

	// bootVerifyReady gates the /health/ready endpoint. Set once the
	// boot-verify canary succeeds.
	bootVerifyReady atomic.Bool

	// warmupReady is never cleared, so a pool dip later does not make the pod NotReady.
	warmupReady atomic.Bool

	// runError holds a fatal error from the run goroutine so Execute can
	// exit non-zero. Set on boot-verify failure, read after svc.Run() returns.
	runError atomic.Pointer[error]

	// abortRun is cancelled when run() terminates the process itself, such as
	// a boot-verify failure, so runWait stops waiting for a stop signal.
	abortRun       context.Context
	abortRunCancel context.CancelFunc
}

func NewRunCommand(n common.Network, apiRequestsCollector prometheus.Collector, executorProviders executors.Providers) cli.Command {
	cmd := &RunCommand{
		ServiceName:            defaultServiceName,
		ConfigFile:             GetDefaultConfigFile(),
		network:                n,
		executorProviders:      executorProviders,
		apiRequestsCollector:   apiRequestsCollector,
		inputsMetricsCollector: spec.NewJobInputsMetricsCollector(),
		prometheusLogHook:      prometheus_helper.NewLogHook(),
		failuresCollector:      prometheus_helper.NewFailuresCollector(),
		healthHelper:           newHealthHelper(),
		buildsHelper:           newBuildsHelper(),
		runAt:                  runAt,
		reloadConfigInterval:   common.ReloadConfigInterval,
		processStateTracker:    process_state.NewTracker(),
		prometheusRegistry:     prometheus.NewRegistry(),
	}

	return common.NewCommand("run", "run multi runner service", cmd)
}

func (mr *RunCommand) log() *logrus.Entry {
	config := mr.configfile.Config()
	concurrent := 0
	if config != nil {
		concurrent = config.Concurrent
	}

	return logrus.WithFields(logrus.Fields{
		"builds":     mr.buildsHelper.buildsCount(),
		"max_builds": concurrent,
	})
}

// Start is the method implementing `github.com/kardianos/service`.`Interface`
// interface. It's responsible for a non-blocking initialization of the process. When it exits,
// the main control flow is passed to runWait() configured as service's RunWait method. Take a look
// into Execute() for details.
func (mr *RunCommand) Start(_ service.Service) error {
	mr.abortBuilds = make(chan os.Signal)
	mr.runInterruptSignal = make(chan os.Signal, 1)
	mr.reloadSignal = make(chan os.Signal, 1)
	mr.configReloaded = make(chan int, 1)
	mr.runFinished = make(chan bool, 1)
	mr.forcefulShutdown = make(chan struct{})
	mr.stopSignals = make(chan os.Signal, 1)
	mr.abortRun, mr.abortRunCancel = context.WithCancel(context.Background())

	signal.Notify(mr.stopSignals, syscall.SIGQUIT, syscall.SIGTERM, os.Interrupt)
	signal.Notify(mr.reloadSignal, syscall.SIGHUP)

	mr.log().Info("Starting multi-runner from ", mr.ConfigFile, "...")

	mr.setupInternalMetrics()

	userModeWarning(false)

	if mr.WorkingDirectory != "" {
		err := os.Chdir(mr.WorkingDirectory)
		if err != nil {
			return err
		}
	}

	err := mr.reloadConfig()
	if err != nil {
		return err
	}

	config := mr.configfile.Config()
	for _, runner := range config.Runners {
		mr.runnerWorkersFeeds.WithLabelValues(runner.ShortDescription(), runner.Name, runner.GetSystemID()).Add(0)
		mr.runnerWorkersFeedFailures.
			WithLabelValues(runner.ShortDescription(), runner.Name, runner.GetSystemID()).
			Add(0)
		mr.runnerWorkerProcessingFailure.
			WithLabelValues(
				workerProcessingFailureOther,
				runner.ShortDescription(), runner.Name, runner.GetSystemID(),
			).
			Add(0)
		mr.runnerWorkerProcessingFailure.
			WithLabelValues(
				workerProcessingFailureNoFreeExecutor,
				runner.ShortDescription(), runner.Name, runner.GetSystemID(),
			).
			Add(0)
		mr.runnerWorkerProcessingFailure.
			WithLabelValues(
				workerProcessingFailureJobFailure,
				runner.ShortDescription(), runner.Name, runner.GetSystemID(),
			).
			Add(0)
	}
	mr.runnerWorkerSlots.Set(0)
	mr.runnerWorkerSlotOperations.WithLabelValues(workerSlotOperationStarted).Add(0)
	mr.runnerWorkerSlotOperations.WithLabelValues(workerSlotOperationStopped).Add(0)

	// Start should not block. Do the actual work async.
	go mr.run()

	return nil
}

func (mr *RunCommand) setupInternalMetrics() {
	mr.runnerWorkersFeeds = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "gitlab_runner_worker_feeds_total",
			Help: "Total number of times that runner worker is fed to the main loop",
		},
		[]string{"runner", "runner_name", "system_id"},
	)

	mr.runnerWorkersFeedFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "gitlab_runner_worker_feed_failures_total",
			Help: "Total number of times that runner worker feeding have failed",
		},
		[]string{"runner", "runner_name", "system_id"},
	)

	mr.runnerWorkerSlots = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitlab_runner_worker_slots_number",
		Help: "Current number of runner worker slots",
	})

	mr.runnerWorkerSlotOperations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "gitlab_runner_worker_slot_operations_total",
			Help: "Total number of runner workers slot operations (starting and stopping slots)",
		},
		[]string{"operation"},
	)

	mr.runnerWorkerProcessingFailure = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "gitlab_runner_worker_processing_failures_total",
			Help: "Total number of failures when processing runner worker",
		},
		[]string{"failure_type", "runner", "runner_name", "system_id"},
	)
}

func nextRunnerToReset(config *common.Config) (*common.RunnerConfig, time.Time) {
	var runnerToReset *common.RunnerConfig
	var runnerResetTime time.Time

	for _, runner := range config.Runners {
		if runner.TokenExpiresAt.IsZero() {
			continue
		}

		expirationInterval := runner.TokenExpiresAt.Sub(runner.TokenObtainedAt)
		resetTime := runner.TokenObtainedAt.Add(
			time.Duration(common.TokenResetIntervalFactor * float64(expirationInterval.Nanoseconds())),
		)
		if runnerToReset == nil || resetTime.Before(runnerResetTime) {
			runnerToReset = runner
			runnerResetTime = resetTime
		}
	}

	return runnerToReset, runnerResetTime
}

func (mr *RunCommand) resetRunnerTokens() {
	for mr.resetOneRunnerToken() {
		// Handling runner authentication token resetting - one by one - until mr.runFinished
		// reports that mr.run() have been finished
	}
}

//nolint:gocognit
func (mr *RunCommand) resetOneRunnerToken() bool {
	var task runAtTask
	runnerResetCh := make(chan *common.RunnerConfig)

	config := mr.configfile.Config()
	runnerToReset, runnerResetTime := nextRunnerToReset(config)
	if runnerToReset != nil {
		task = mr.runAt(runnerResetTime, func() {
			runnerResetCh <- runnerToReset
		})
	}

	select {
	case runner := <-runnerResetCh:
		// When the FF is enabled, the token is not reset, however, a message is logged to warn the user
		// that his token is about to expire
		if runner.IsFeatureFlagOn(featureflags.DisableAutomaticTokenRotation) {
			mr.log().WithFields(logrus.Fields{
				"runner":    runner.ShortDescription(),
				"system_id": runner.GetSystemID(),
			}).Warningln("Automatic token rotation is disabled; the runner token is about to expire")
			return false
		}

		var updated bool
		if err := mr.configfile.Load(configfile.WithMutateOnLoad(func(cfg *common.Config) error {
			runnerCfg, err := cfg.RunnerByToken(runner.Token)
			if err != nil {
				return fmt.Errorf("resetting token for runner: %w", err)
			}

			updated = common.ResetToken(mr.network, runnerCfg, runnerCfg.GetSystemID(), "")
			return nil
		})); err != nil {
			mr.log().WithError(err).Errorln("Failed to load config (token reset)")
		}

		if updated {
			if err := mr.configfile.Save(); err != nil {
				mr.log().WithError(err).Errorln("Failed to save config")
			}
		}

	case <-mr.runFinished:
		if task != nil {
			task.cancel()
		}
		return false
	case <-mr.configReloaded:
		if task != nil {
			task.cancel()
		}
	}

	return true
}

func (mr *RunCommand) reloadConfig() error {
	if err := mr.configfile.Load(configfile.WithMutateOnLoad(func(cfg *common.Config) error {
		cfg.User = mr.User
		return nil
	})); err != nil {
		return err
	}

	// Set log level
	if err := mr.updateLoggingConfiguration(); err != nil {
		return err
	}

	mr.reloadUsageLogger()

	config := mr.configfile.Config()
	mr.healthHelper.healthy = nil
	mr.log().Println("Configuration loaded")

	// Warn about legacy /ci URL suffix in runner configurations, and about
	// runners with an empty or whitespace-only token that will be silently
	// skipped during job polling.
	for _, runner := range config.Runners {
		runner.WarnOnLegacyCIURL()
		if !runner.HasToken() {
			mr.log().WithFields(logrus.Fields{
				"runner":      runner.ShortDescription(),
				"runner_name": runner.Name,
			}).Warningln("Runner token is empty or whitespace; this runner will be skipped during job polling. " +
				"Check the 'token' field in your config.toml for this runner.")
		}

		// runner ID is a mandatory field for Suspendable Environments feature
		if runner.ID <= 0 && runner.IsFeatureFlagOn(featureflags.SuspendableEnvironments) {
			mr.log().WithFields(logrus.Fields{
				"runner":      runner.ShortDescription(),
				"runner_name": runner.Name,
			}).Warningln("Runner has FF_SUSPENDABLE_ENVIRONMENTS enabled but no id set (or id = 0); " +
				"suspend/resume jobs routed to this runner will fail when resumed. Run " +
				"`gitlab-runner register` to register this runner and populate id in config.toml, or " +
				"add the id GitLab assigned to this runner (visible on the runner's details page) to " +
				"the [[runners]] section manually if it's already registered.")
		}
	}

	mr.checkConfigConcurrency(config)
	if c, err := config.Masked(); err == nil {
		mr.log().Debugln(helpers.ToYAML(c))
	}

	// initialize sentry
	slh := sentry.LogHook{}
	if config.SentryDSN != nil {
		var err error
		slh, err = sentry.NewLogHook(*config.SentryDSN)
		if err != nil {
			mr.log().WithError(err).Errorln("Sentry failure")
		}
	}
	mr.sentryLogHookMutex.Lock()
	mr.sentryLogHook = slh
	mr.sentryLogHookMutex.Unlock()

	if config.ConnectionMaxAge != nil && mr.network != nil {
		mr.networkMutex.Lock()
		mr.network.SetConnectionMaxAge(*config.ConnectionMaxAge)
		mr.networkMutex.Unlock()
	}

	mr.configReloaded <- 1

	return nil
}

func (mr *RunCommand) updateLoggingConfiguration() error {
	reloadNeeded := false

	config := mr.configfile.Config()

	level := "info"
	if config.LogLevel != nil {
		level = *config.LogLevel
	}
	if !log.Configuration().IsLevelSetWithCli() {
		err := log.Configuration().SetLevel(level)
		if err != nil {
			return err
		}

		reloadNeeded = true
	}

	format := log.FormatRunner
	if config.LogFormat != nil {
		format = *config.LogFormat
	}
	if !log.Configuration().IsFormatSetWithCli() {
		err := log.Configuration().SetFormat(format)
		if err != nil {
			return err
		}

		reloadNeeded = true
	}

	if reloadNeeded {
		log.Configuration().ReloadConfiguration()
	}

	log.SetFieldMapping(config.ResolvedLogFieldMapping())

	return nil
}

// usageLoggerHolder wraps usage_log.Storage so we can store nil
// in atomic.Value (which panics on bare nil interface values).
type usageLoggerHolder struct{ s usage_log.Storage }

func (mr *RunCommand) loadUsageLogger() usage_log.Storage {
	h, _ := mr.usageLogger.Load().(usageLoggerHolder)
	return h.s
}

func (mr *RunCommand) storeUsageLogger(s usage_log.Storage) {
	mr.usageLogger.Store(usageLoggerHolder{s})
}

func (mr *RunCommand) reloadUsageLogger() {
	mr.usageLoggerClose()

	config := mr.configfile.Config()
	if config.Experimental == nil || !config.Experimental.UsageLogger.Enabled {
		mr.log().Info("Usage logger disabled")
		return
	}

	ulConfig := config.Experimental.UsageLogger
	writerNames := ulConfig.GetWriters()

	mr.log().WithField("writers", writerNames).Info("Usage logger enabled")

	availableWriters := map[string]func(conf common.UsageLogger) usage_log.Storage{
		"logrotate":        mr.createLogrotateWriter,
		"snowplow_billing": mr.createSnowplowBillingWriter,
	}

	var writers []usage_log.Storage
	for _, name := range writerNames {
		wf, ok := availableWriters[name]
		if !ok {
			mr.log().WithField("writer", name).Error("Unknown usage logger writer, skipping")
			continue
		}

		if w := wf(ulConfig); w != nil {
			writers = append(writers, w)
		}
	}

	if logger := usage_log.NewLogger(writers...); logger != nil {
		mr.storeUsageLogger(logger)
	}
}

func (mr *RunCommand) createLogrotateWriter(ulConfig common.UsageLogger) usage_log.Storage {
	// Support both new and old (deprecated) config format
	logDir := ulConfig.Logrotate.LogDir
	if logDir == "" {
		logDir = ulConfig.LogDir //nolint:staticcheck // Fallback to deprecated field
	}
	if logDir == "" {
		logDir = filepath.Join(filepath.Dir(mr.ConfigFile), "usage-log")
	}

	maxBackupFiles := ulConfig.Logrotate.MaxBackupFiles
	if maxBackupFiles == nil {
		maxBackupFiles = ulConfig.MaxBackupFiles //nolint:staticcheck // Fallback to deprecated field
	}

	maxRotationAge := ulConfig.Logrotate.MaxRotationAge
	if maxRotationAge == nil {
		maxRotationAge = ulConfig.MaxRotationAge //nolint:staticcheck // Fallback to deprecated field
	}

	labels := ulConfig.Logrotate.Labels
	if len(labels) == 0 {
		labels = ulConfig.Labels //nolint:staticcheck // Fallback to deprecated field
	}

	options := []logrotate.Option{
		logrotate.WithLogDirectory(logDir),
	}

	logFields := logrus.Fields{
		"log_dir": logDir,
	}

	if maxBackupFiles != nil && *maxBackupFiles > 0 {
		options = append(options, logrotate.WithMaxBackupFiles(*maxBackupFiles))
		logFields["max_backup_files"] = *maxBackupFiles
	}

	if maxRotationAge != nil && maxRotationAge.Nanoseconds() > 0 {
		options = append(options, logrotate.WithMaxRotationAge(*maxRotationAge))
		logFields["max_rotation_age"] = *maxRotationAge
	}

	if len(labels) > 0 {
		options = append(options, logrotate.WithLabels(labels))
	}

	mr.log().WithFields(logFields).Debug("Logrotate configuration loaded")
	return logrotate.New(options...)
}

// resolveSkipOIDCIfUnsupportedCloud defaults to true when unset (nil) so OIDC is skipped
// on unsupported clouds, but honours an explicit false. The value must be passed to
// snowplow.WithOIDC unconditionally: an empty option set makes the writer default it back
// to true, silently discarding an explicit false.
func resolveSkipOIDCIfUnsupportedCloud(cfg *bool) bool {
	return cfg == nil || *cfg
}

func (mr *RunCommand) createSnowplowBillingWriter(ulConfig common.UsageLogger) usage_log.Storage {
	collectorURI := ulConfig.Snowplow.CollectorURI
	if collectorURI == "" {
		mr.log().Error("Snowplow collector_uri not configured, snowplow_billing writer not enabled for usage logger")
		return nil
	}

	logFields := logrus.Fields{
		"collector_uri": collectorURI,
	}

	options := []snowplow.Option{
		snowplow.WithPrometheusRegistry(mr.prometheusRegistry),
	}

	if ulConfig.Snowplow.AppID != "" {
		options = append(options, snowplow.WithAppID(ulConfig.Snowplow.AppID))
		logFields["app_id"] = ulConfig.Snowplow.AppID
	}
	if ulConfig.Snowplow.Category != "" {
		options = append(options, snowplow.WithCategory(ulConfig.Snowplow.Category))
		logFields["category"] = ulConfig.Snowplow.Category
	}
	if ulConfig.Snowplow.Realm != "" {
		options = append(options, snowplow.WithRealm(ulConfig.Snowplow.Realm))
		logFields["realm"] = ulConfig.Snowplow.Realm
	}
	if ulConfig.Snowplow.DeploymentType != "" {
		options = append(options, snowplow.WithDeploymentType(ulConfig.Snowplow.DeploymentType))
		logFields["deployment_type"] = ulConfig.Snowplow.DeploymentType
	}
	if len(ulConfig.Snowplow.Metadata) > 0 {
		options = append(options, snowplow.WithMetadata(ulConfig.Snowplow.Metadata))
	}
	if ulConfig.Snowplow.EnableOIDC {
		// Pass the resolved value unconditionally so an explicit
		// skip_oidc_if_unsupported_cloud = false is honoured instead of being
		// overridden by the writer's empty-options default.
		skipIfUnsupported := resolveSkipOIDCIfUnsupportedCloud(ulConfig.Snowplow.SkipOIDCIfUnsupportedCloud)
		options = append(options, snowplow.WithOIDC(oidc.WithSkipIfUnsupportedCloud(skipIfUnsupported)))
		logFields["oidc_enabled"] = true
		logFields["skip_oidc_if_unsupported_cloud"] = skipIfUnsupported
	}
	// Default to true: runner_system_failure jobs are not billable.
	// The reason is passed in to avoid an import cycle
	// (helpers/usage_log/snowplow -> common -> helpers/usage_log).
	if ulConfig.Snowplow.SkipRunnerSystemFailure == nil || *ulConfig.Snowplow.SkipRunnerSystemFailure {
		options = append(options, snowplow.WithSkipFailureReason(string(common.RunnerSystemFailure)))
		logFields["skip_runner_system_failure"] = true
	}

	if len(ulConfig.Snowplow.BatchDeliveryDurationBuckets) > 0 {
		options = append(options, snowplow.WithBatchDeliveryDurationBuckets(ulConfig.Snowplow.BatchDeliveryDurationBuckets))
	}

	splog := mr.log().WithFields(logFields)

	options = append(options, snowplow.WithCallback(func(successes []labkitsnowplow.SendResult, failures []labkitsnowplow.SendResult) {
		for _, s := range successes {
			splog.WithFields(logrus.Fields{
				"events_count": s.EventCount,
			}).Info("snowplow_billing usage events successfully sent")
		}

		for _, f := range failures {
			splog.
				WithFields(logrus.Fields{
					"events_count":        f.EventCount,
					fields.HTTPStatusCode: f.StatusCode,
				}).
				WithError(f.Err).
				Error("Failed to send snowplow_billing usage events")
		}
	}))

	splog.Debug("snowplow_billing configuration loaded")

	writer, err := snowplow.New(mr.log().WithFields(logFields), collectorURI, options...)
	if err != nil {
		mr.log().WithError(err).Error("Failed to create snowplow_billing writer, snowplow_billing writer not enabled for usage logger")
		return nil
	}

	return writer
}

// run is the main method of RunCommand. It's started asynchronously by services support
// through `Start` method and is responsible for initializing all goroutines handling
// concurrent, multi-runner execution of jobs.
// When mr.stopSignal is broadcasted (after `Stop` is called by services support)
// this method waits for all workers to be terminated and closes the mr.runFinished
// channel, which is the signal that the command was properly terminated (this is the only
// valid, properly terminated exit flow for `gitlab-runner run`).
func (mr *RunCommand) run() {
	// Before setupMetricsAndDebugServer: providers build metrics from the config in Init.
	mr.initUsedExecutorProviders()

	mr.setupMetricsAndDebugServer()
	mr.setupSessionServer()

	go mr.resetRunnerTokens()

	runners := make(chan *common.RunnerConfig)
	go mr.feedRunners(runners)

	// Boot-verify gates /health/ready. On failure, drain providers, record the
	// error for a non-zero exit, then cancel abortRun so runWait returns and
	// the service framework shuts the process down.
	if err := mr.runBootVerify(); err != nil {
		mr.log().WithError(err).Error("Boot-verify canary failed, draining and exiting")
		mr.runError.Store(&err)
		mr.shutdownUsedExecutorProviders()
		close(mr.runFinished)
		mr.abortRunCancel()
		return
	}
	mr.bootVerifyReady.Store(true)

	stopSweep := mr.startRuntimeEnvironmentSweep()

	startWorker := make(chan int)
	stopWorker := make(chan bool)
	go mr.startWorkers(startWorker, stopWorker, runners)

	workerIndex := 0

	mr.processStateTracker.SetRunning()

	// Update number of workers and reload configuration.
	// Exits when mr.runInterruptSignal receives a signal.
	for mr.stopSignal == nil {
		signaled := mr.updateWorkers(&workerIndex, startWorker, stopWorker)
		if signaled != nil {
			break
		}

		signaled = mr.updateConfig()
		if signaled != nil {
			break
		}
	}

	// The sweep uses the providers, so it must stop before they shut down.
	stopSweep()

	// Workers exit when their current job is done; providers need not wait for that.
	mr.beginShutdownOfExecutorProviders()

	// Wait for workers to shut down
	mr.stopWorkers(stopWorker)
	mr.log().Info("All workers stopped.")

	mr.shutdownUsedExecutorProviders()
	mr.log().Info("All executor providers shut down.")

	mr.network.WaitForFinalUpdates()
	mr.log().Info("All final job updates sent.")

	close(mr.runFinished)

	mr.log().Info("Can exit now!")
}

// startRuntimeEnvironmentSweep starts the suspended environment cleanup loop
// and returns a function that stops it and waits for it to exit.
func (mr *RunCommand) startRuntimeEnvironmentSweep() func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	loop := &runtimeEnvironmentSweepLoop{
		providers: mr.executorProviders,
		config:    mr.configfile.Config,
		now:       time.Now,
		log:       mr.log(),
	}

	go func() {
		defer close(done)
		loop.run(ctx, runtimeEnvironmentSweepInterval)
	}()

	return func() {
		cancel()
		<-done
	}
}

func (mr *RunCommand) initUsedExecutorProviders() {
	mr.log().Info("Initializing executor providers")

	config := mr.configfile.Config()
	for _, provider := range mr.executorProviders.All() {
		managedProvider, ok := provider.(common.ManagedExecutorProvider)
		if ok {
			managedProvider.Init(config)
		}
	}
}

func (mr *RunCommand) beginShutdownOfExecutorProviders() {
	config := mr.configfile.Config()
	for _, provider := range mr.executorProviders.All() {
		if p, ok := provider.(common.ShutdownAwareExecutorProvider); ok {
			p.BeginShutdown(config)
		}
	}
}

func (mr *RunCommand) shutdownUsedExecutorProviders() {
	config := mr.configfile.Config()
	shutdownTimeout := config.GetShutdownTimeout()

	logger := mr.log().WithField("shutdown-timeout", shutdownTimeout)
	logger.Info("Shutting down executor providers")

	ctx, cancelFn := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelFn()

	wg := new(sync.WaitGroup)
	for _, provider := range mr.executorProviders.All() {
		managedProvider, ok := provider.(common.ManagedExecutorProvider)
		if ok {
			wg.Add(1)
			go func(p common.ManagedExecutorProvider) {
				defer wg.Done()
				p.Shutdown(ctx, config)
			}(managedProvider)
		}
	}

	wg.Wait()

	if ctx.Err() != nil {
		logger.Warn("Executor providers shutdown timeout exceeded")
	}
}

func listenAddress(cfg *common.Config, address string) (string, error) {
	if address == "" {
		address = cfg.ListenAddress
	}
	if address == "" {
		return "", nil
	}

	_, port, err := net.SplitHostPort(address)
	if err != nil && !strings.Contains(err.Error(), "missing port in address") {
		return "", err
	}

	if port == "" {
		return fmt.Sprintf("%s:%d", address, common.DefaultMetricsServerPort), nil
	}
	return address, nil
}

func (mr *RunCommand) setupMetricsAndDebugServer() {
	listenAddress, err := listenAddress(mr.configfile.Config(), mr.ListenAddress)
	if err != nil {
		mr.log().Errorf("invalid listen address: %s", err.Error())
		return
	}

	if listenAddress == "" {
		mr.log().Info("listen_address not defined, metrics & debug endpoints disabled")
		return
	}

	// We separate out the listener creation here so that we can return an error if
	// the provided address is invalid or there is some other listener error.
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		mr.log().WithError(err).Fatal("Failed to create listener for metrics server")
	}

	mux := http.NewServeMux()

	go func() {
		err := http.Serve(listener, mux)
		if err != nil {
			mr.log().WithError(err).Fatal("Metrics server terminated")
		}
	}()

	mr.serveMetrics(mux)
	mr.serveDebugData(mux)
	mr.servePprof(mux)

	mr.log().
		WithField("address", listenAddress).
		Info("Metrics server listening")
}

func (mr *RunCommand) serveMetrics(mux *http.ServeMux) {
	// Metrics about the runner's business logic.
	mr.prometheusRegistry.MustRegister(&mr.buildsHelper)
	// Metrics about runner workers health
	mr.prometheusRegistry.MustRegister(&mr.healthHelper)
	// Metrics about configuration file accessing
	mr.prometheusRegistry.MustRegister(mr.configfile.AccessCollector())
	// Metrics about concurrency slots
	mr.prometheusRegistry.MustRegister(mr)
	// Metrics about job inputs interpolation
	mr.prometheusRegistry.MustRegister(mr.inputsMetricsCollector)
	// Metrics about API connections
	mr.prometheusRegistry.MustRegister(mr.apiRequestsCollector)
	// Metrics about the Job Router circuit breaker
	if rc, ok := mr.network.(*router.Client); ok {
		mr.prometheusRegistry.MustRegister(rc)
	}
	// Metrics about jobs failures
	mr.prometheusRegistry.MustRegister(mr.failuresCollector)
	// Metrics about caught errors
	mr.prometheusRegistry.MustRegister(&mr.prometheusLogHook)
	// Metric providing info about current state of the GitLab Runner process
	mr.prometheusRegistry.MustRegister(mr.processStateTracker)
	// Metrics about the program's build version.
	mr.prometheusRegistry.MustRegister(common.AppVersion.NewMetricsCollector())
	// Go-specific metrics about the process (GC stats, goroutines, etc.).
	mr.prometheusRegistry.MustRegister(collectors.NewGoCollector())
	// Go-unrelated process metrics (memory usage, file descriptors, etc.).
	mr.prometheusRegistry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	// Register all executor provider collectors
	for _, provider := range mr.executorProviders.All() {
		if collector, ok := provider.(prometheus.Collector); ok && collector != nil {
			mr.prometheusRegistry.MustRegister(collector)
		}
	}

	// Register all cache adapter collectors
	for _, collector := range cache.Collectors() {
		mr.prometheusRegistry.MustRegister(collector)
	}

	// restrictHTTPMethods should be used on all promhttp handlers
	// In this specific instance, the handler is uninstrumented, so isn't as
	// important. But in the future, if any other promhttp handlers are added
	// they too should be wrapped and restricted.
	// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/27194
	mux.Handle(
		"/metrics",
		restrictHTTPMethods(
			promhttp.HandlerFor(mr.prometheusRegistry, promhttp.HandlerOpts{}),
			http.MethodGet, http.MethodHead,
		),
	)
}

func (mr *RunCommand) serveDebugData(mux *http.ServeMux) {
	mux.HandleFunc("/debug/jobs/list", mr.buildsHelper.ListJobsHandler)
	mux.HandleFunc("/debug/process/state", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
		rw.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintln(rw, mr.processStateTracker.CurrentState())
	})
	mux.HandleFunc("/health/ready", mr.serveHealthReady)
}

func (mr *RunCommand) serveHealthReady(w http.ResponseWriter, _ *http.Request) {
	if !mr.bootVerifyReady.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("boot-verify pending\n"))
		return
	}

	if ready, pending := mr.providersWarmupReady(); !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(pending + "\n"))
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready\n"))
}

func (mr *RunCommand) providersWarmupReady() (bool, string) {
	if mr.warmupReady.Load() {
		return true, ""
	}

	runners := mr.configfile.Config().Runners
	var pending []string
	for name, provider := range mr.executorProviders.All() {
		reporter, ok := provider.(common.WarmupReporter)
		if !ok {
			continue
		}

		var served []*common.RunnerConfig
		for _, runner := range runners {
			if runner.Executor == name {
				served = append(served, runner)
			}
		}
		if ready, msg := reporter.WarmupReady(served); !ready {
			pending = append(pending, msg)
		}
	}

	if len(pending) > 0 {
		return false, strings.Join(pending, "; ")
	}

	mr.warmupReady.Store(true)
	return true, ""
}

func (mr *RunCommand) servePprof(mux *http.ServeMux) {
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
}

// restrictHTTPMethods wraps a http.Handler and returns a http.Handler that
// restricts methods only to those provided.
func restrictHTTPMethods(handler http.Handler, methods ...string) http.Handler {
	supported := map[string]struct{}{}
	for _, method := range methods {
		supported[method] = struct{}{}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := supported[r.Method]; !ok {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		handler.ServeHTTP(w, r)
	})
}

func (mr *RunCommand) setupSessionServer() {
	config := mr.configfile.Config()
	if config.SessionServer.ListenAddress == "" {
		mr.log().Info("[session_server].listen_address not defined, session endpoints disabled")
		return
	}

	// Create a wrapper function that handles the error from findSessionByURL
	findSessionWrapper := func(url string) *session.Session {
		sess, err := mr.buildsHelper.findSessionByURL(url)
		if err != nil {
			mr.log().WithError(err).WithField("url", url).Warn("Failed to find session by URL")
			return nil
		}
		return sess
	}

	var err error
	mr.sessionServer, err = session.NewServer(
		session.ServerConfig{
			AdvertiseAddress: config.SessionServer.AdvertiseAddress,
			ListenAddress:    config.SessionServer.ListenAddress,
			ShutdownTimeout:  config.GetShutdownTimeout(),
		},
		mr.log(),
		certificate.X509Generator{},
		findSessionWrapper,
	)
	if err != nil {
		mr.log().WithError(err).Fatal("Failed to create session server")
	}

	go func() {
		err := mr.sessionServer.Start()
		if err != nil {
			mr.log().WithError(err).Fatal("Session server terminated")
		}
	}()

	mr.log().
		WithField("address", config.SessionServer.ListenAddress).
		Info("Session server listening")
}

// feedRunners works until a stopSignal was saved.
// It is responsible for feeding the runners (workers) to channel, which
// asynchronously ends with job requests being made and jobs being executed
// by concurrent workers.
// This is also the place where check interval is calculated and
// applied.
func (mr *RunCommand) feedRunners(runners chan *common.RunnerConfig) {
	for mr.stopSignal == nil {
		mr.log().Debugln("Feeding runners to channel")
		config := mr.configfile.Config()

		// If no runners wait full interval to test again
		if len(config.Runners) == 0 {
			time.Sleep(config.GetCheckInterval())
			continue
		}

		interval := config.GetCheckInterval() / time.Duration(len(config.Runners))

		// Feed runner with waiting exact amount of time
		for _, runner := range config.Runners {
			mr.feedRunner(runner, runners)
			time.Sleep(interval)
		}
	}

	mr.log().
		WithField("StopSignal", mr.stopSignal).
		Debug("Stopping feeding runners to channel")
}

func (mr *RunCommand) feedRunner(runner *common.RunnerConfig, runners chan *common.RunnerConfig) {
	if !runner.HasToken() {
		mr.runnerWorkersFeedFailures.WithLabelValues(runner.ShortDescription(), runner.Name, runner.GetSystemID()).Inc()
		return
	}

	if !mr.healthHelper.isHealthy(runner) {
		mr.runnerWorkersFeedFailures.WithLabelValues(runner.ShortDescription(), runner.Name, runner.GetSystemID()).Inc()
		return
	}

	mr.runnerWorkersFeeds.WithLabelValues(runner.ShortDescription(), runner.Name, runner.GetSystemID()).Inc()
	mr.log().WithField("runner", runner.ShortDescription()).Debugln("Feeding runner to channel")
	runners <- runner
}

// startWorkers is responsible for starting the workers (up to the number
// defined by `concurrent`) and assigning a runner processing method to them.
func (mr *RunCommand) startWorkers(startWorker chan int, stopWorker chan bool, runners chan *common.RunnerConfig) {
	for mr.stopSignal == nil {
		id := <-startWorker
		go mr.processRunners(id, stopWorker, runners)
	}
}

// processRunners is responsible for processing a Runner on a worker (when received
// a runner information sent to the channel by feedRunners) and for terminating the worker
// (when received an information on stoWorker chan - provided by updateWorkers)
func (mr *RunCommand) processRunners(id int, stopWorker chan bool, runners chan *common.RunnerConfig) {
	mr.log().
		WithField("worker", id).
		Debugln("Starting worker")

	mr.runnerWorkerSlotOperations.WithLabelValues(workerSlotOperationStarted).Inc()

	for mr.stopSignal == nil {
		select {
		case runner := <-runners:
			err := mr.processRunner(id, runner, runners)
			if err != nil {
				logger := mr.log().
					WithFields(logrus.Fields{
						"runner":      runner.ShortDescription(),
						"runner_name": runner.Name,
						"executor":    runner.Executor,
					}).WithError(err)

				l, failureType := loggerAndFailureTypeFromError(logger, err)
				l("Failed to process runner")
				mr.runnerWorkerProcessingFailure.
					WithLabelValues(failureType, runner.ShortDescription(), runner.Name, runner.GetSystemID()).
					Inc()
			}

		case <-stopWorker:
			mr.log().
				WithField("worker", id).
				Debugln("Stopping worker")

			mr.runnerWorkerSlotOperations.WithLabelValues(workerSlotOperationStopped).Inc()

			return
		}
	}
	<-stopWorker
}

func loggerAndFailureTypeFromError(logger logrus.FieldLogger, err error) (func(args ...any), string) {
	var NoFreeExecutorError *common.NoFreeExecutorError
	if errors.As(err, &NoFreeExecutorError) {
		return logger.Debug, workerProcessingFailureNoFreeExecutor
	}

	var BuildError *common.BuildError
	if errors.As(err, &BuildError) {
		return logger.Debug, workerProcessingFailureJobFailure
	}

	return logger.Warn, workerProcessingFailureOther
}

// processRunner is responsible for handling one job on a specified runner.
// First it acquires the Build to check if `limit` was met. If it's still in the capacity
// it creates the debug session (for debug terminal), triggers a job request to configured
// GitLab instance and finally creates and finishes the job.
// To speed-up jobs handling before starting the job this method "requeues" the runner to another
// worker (by feeding the channel normally handled by feedRunners).
func (mr *RunCommand) processRunner(id int, runner *common.RunnerConfig, runners chan *common.RunnerConfig) error {
	runnerFields := logrus.Fields{
		"runner":      runner.ShortDescription(),
		"runner_name": runner.Name,
	}

	mr.log().WithFields(runnerFields).Debugln("Processing runner")

	provider := mr.executorProviders.GetByName(runner.Executor)
	if provider == nil {
		mr.log().
			WithFields(runnerFields).
			Errorf("Executor %q is not known; marking Runner as unhealthy", runner.Executor)
		mr.healthHelper.markHealth(runner, false)

		return nil
	}

	mr.log().WithField("runner", runner.ShortDescription()).Debug("Acquiring job slot")
	if !mr.buildsHelper.acquireBuild(runner) {
		logrus.WithFields(runnerFields).WithField("worker", id).Debug("Failed to request job, runner limit met")

		return nil
	}
	defer mr.buildsHelper.releaseBuild(runner)

	// Acquire request for job
	// We must ensure that this is released after the job request, or earlier if there's an
	// error before the job request is made.
	mr.log().WithFields(runnerFields).Debug("Acquiring request slot")
	if !mr.buildsHelper.acquireRequest(runner) {
		mr.log().WithFields(runnerFields).
			Debugln("Failed to request job: 'request_concurrency' already reached, see https://docs.gitlab.com/runner/configuration/advanced-configuration/#the-runners-section")
		return nil
	}

	mr.log().WithFields(runnerFields).Debug("Acquiring executor from provider")
	executorData, err := provider.Acquire(runner)
	if err != nil {
		// Release job request
		mr.buildsHelper.releaseRequest(runner, false, false)

		return fmt.Errorf("failed to update executor: %w", err)
	}
	// The build releases the executor before its final job update, which can
	// wait minutes for GitLab to accept it. The defer covers every other path.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			// A failed release must not change the result of the job.
			defer func() {
				if r := recover(); r != nil {
					mr.log().WithFields(runnerFields).
						Errorf("Panic while releasing executor: %v\n%s", r, debug.Stack())
				}
			}()
			provider.Release(runner, executorData)
		})
	}
	defer release()

	return mr.processBuildOnRunner(runner, runners, provider, executorData, release)
}

func (mr *RunCommand) processBuildOnRunner(
	runner *common.RunnerConfig,
	runners chan *common.RunnerConfig,
	provider common.ExecutorProvider,
	executorData common.ExecutorData,
	release func(),
) error {
	buildSession, sessionInfo, err := mr.createSession(provider)
	if err != nil {
		// Release job request
		mr.buildsHelper.releaseRequest(runner, false, false)
		return err
	}

	// Receive a new build
	jobData, retried := mr.fetchJob(runner, sessionInfo)
	// Release job request before ProcessJob and mark-running UpdateJob so a
	// rate-limited (429) PUT /jobs/:id cannot stall new job pickup.
	mr.buildsHelper.releaseRequest(runner, jobData != nil, retried)
	if jobData == nil {
		return nil
	}

	trace, err := mr.prepareJob(runner, jobData)
	if err != nil || trace == nil {
		return err
	}
	defer func() { mr.traceOutcome(trace, err) }()

	// Create a new build
	build, err := common.NewBuild(*jobData, runner, mr.abortBuilds, executorData, provider)
	if err != nil {
		return err
	}
	build.Session = buildSession
	build.ArtifactUploader = mr.network.UploadRawArtifacts
	build.ReleaseExecutorCapacity = release

	trace.SetDebugModeEnabled(build.IsDebugModeEnabled())

	tracingFeature := jobData.Features.Tracing
	tr, stop := tracer(mr.log(), tracingFeature)
	defer func() {
		stopErr := stop()
		if stopErr != nil {
			mr.log().WithError(stopErr).Warn("Error stopping trace provider")
		}
	}()
	ctx := tracerContext(context.Background(), mr.log(), tracingFeature)
	ctx, span := tr.Start(ctx, spanNameJobExecution)
	defer span.End()
	defer func() {
		span.SetAttributes(spanAttrJobStatus.String(build.CurrentState().String()))
	}()
	setJobSpanAttributes(span, build, runner)

	// Add build to list of builds to assign numbers
	mr.buildsHelper.addBuild(build)

	fields := logrus.Fields{
		"runner":                runner.ShortDescription(),
		"runner_name":           runner.Name,
		"repo_url":              build.RepoCleanURL(),
		"time_in_queue_seconds": build.JobInfo.TimeInQueueSeconds,
		"queue_size":            build.JobInfo.QueueSize,
		"queue_depth":           build.JobInfo.QueueDepth,
	}

	maps.Copy(fields, build.LogFields())

	mr.log().WithFields(fields).Infoln("Added job to processing list")
	defer mr.finishBuild(runner, build, fields)
	if !runner.GetStrictCheckInterval() {
		// Process the same runner by different worker again
		// to speed up taking the builds
		mr.requeueRunner(runner, runners)
	}
	// Process a build
	return build.Run(ctx, mr.configfile.Config(), trace)
}

func (mr *RunCommand) traceOutcome(trace common.JobTrace, err error) {
	if err != nil {
		fmt.Fprintln(trace, err.Error())

		logTerminationError(
			mr.log(),
			"Fail",
			trace.Fail(err, common.JobFailureData{Reason: common.RunnerSystemFailure}),
		)

		return
	}

	logTerminationError(mr.log(), "Success", trace.Success())
}

func logTerminationError(logger logrus.FieldLogger, name string, err error) {
	if err != nil {
		logger.WithError(err).Errorf("Job trace termination %q failed", name)
	}
}

// finishBuild is invoked via defer from processBuildOnRunner when a build
// finishes. It removes the build from the active list and forwards a usage
// log record to all configured writers. Per-writer filtering (e.g. dropping
// runner_system_failure jobs from billing events) is handled inside the
// individual writers.
func (mr *RunCommand) finishBuild(runner *common.RunnerConfig, build *common.Build, fields logrus.Fields) {
	if !mr.buildsHelper.removeBuild(build) {
		return
	}

	mr.log().WithFields(fields).Infoln("Removed job from processing list")

	// Synthetic builds (the boot-verify canary) have no GitLab job behind them
	// and must never produce billing or usage-log records.
	if build.Synthetic {
		return
	}

	record, err := common.UsageLogRecordFrom(runner, build)
	if err != nil {
		mr.log().WithError(err).Error("Failed to create usage log record")
		return
	}

	mr.usageLoggerStore(record)
}

func (mr *RunCommand) usageLoggerStore(record usage_log.Record) {
	logger := mr.loadUsageLogger()
	if logger == nil {
		return
	}

	l := mr.log().WithField("job_url", record.Job.URL)
	l.Info("Storing usage log information")

	err := logger.Store(record)
	if err != nil {
		l.WithError(err).Error("Failed to store usage log information")
	}
}

// createSession checks if debug server is supported by configured executor and if the
// debug server was configured. If both requirements are met, then it creates a debug session
// that will be assigned to newly created job.
func (mr *RunCommand) createSession(provider common.ExecutorProvider) (*session.Session, *common.SessionInfo, error) {
	var features common.FeaturesInfo

	if err := provider.GetFeatures(&features); err != nil {
		return nil, nil, err
	}

	if mr.sessionServer == nil || !features.Session {
		return nil, nil, nil
	}

	sess, err := session.NewSession(mr.log())
	if err != nil {
		return nil, nil, err
	}

	sessionInfo := &common.SessionInfo{
		URL:           mr.sessionServer.AdvertiseAddress + sess.Endpoint,
		Certificate:   string(mr.sessionServer.CertificatePublicKey),
		Authorization: sess.Token,
	}

	return sess, sessionInfo, err
}

// fetchJob sends one job request to GitLab and returns the job, or nil if
// GitLab returned none.
//
// The returned `retried` flag covers only this job request. ProcessJob and
// UpdateJob run later in prepareJob, so their retries cannot pollute the
// adaptive-concurrency signal.
func (mr *RunCommand) fetchJob(
	runner *common.RunnerConfig,
	sessionInfo *common.SessionInfo,
) (*spec.Job, bool) {
	reqCtx, retriedFlag := network.WithRetryTracker(context.Background())

	jobData, healthy := mr.doJobRequest(reqCtx, runner, sessionInfo)
	retried := retriedFlag.Load()
	mr.healthHelper.markHealth(runner, healthy)

	return jobData, retried
}

func (mr *RunCommand) prepareJob(
	runner *common.RunnerConfig,
	jobData *spec.Job,
) (common.JobTrace, error) {
	// Inject metrics collector into JobInputs
	jobData.Inputs.SetMetricsCollector(mr.inputsMetricsCollector)

	// Make sure to always close output
	jobCredentials := &common.JobCredentials{
		ID:                   jobData.ID,
		JobURL:               jobData.JobURL(),
		Token:                jobData.Token,
		JobScopedRunnerToken: jobData.JobScopedRunnerToken,
	}

	trace, err := mr.network.ProcessJob(*runner, jobCredentials)
	if err != nil {
		jobInfo := common.UpdateJobInfo{
			ID:            jobCredentials.ID,
			State:         common.Failed,
			FailureReason: common.RunnerSystemFailure,
		}

		// send failure once
		mr.network.UpdateJob(*runner, jobCredentials, jobInfo)
		return nil, err
	}

	if err := errors.Join(jobData.UnsupportedOptions(),
		jobData.ValidateStepsJobRequest(mr.executorSupportsNativeSteps(runner))); err != nil {
		_, _ = trace.Write([]byte(err.Error() + "\n"))

		err = trace.Fail(err, common.JobFailureData{
			Reason:   common.RunnerSystemFailure,
			ExitCode: common.ExitCodeUnsupportedOptions,
		})
		logTerminationError(mr.log(), "Fail", err)

		return nil, err
	}

	trace.SetFailuresCollector(mr.failuresCollector)

	updateResult := mr.network.UpdateJob(*runner, jobCredentials, common.UpdateJobInfo{
		ID:    jobCredentials.ID,
		State: common.Running,
	})

	if updateResult.State == common.UpdateAbort {
		trace.Finish()
		return nil, nil
	}

	if updateResult.CancelRequested {
		err := trace.Fail(common.ErrJobCanceled, common.JobFailureData{Reason: common.JobCanceled})
		logTerminationError(mr.log(), "Fail", err)
		return nil, nil
	}

	return trace, nil
}

func (mr *RunCommand) executorSupportsNativeSteps(runnerConfig *common.RunnerConfig) bool {
	netCli, ok := mr.network.(*network.GitLabClient)
	return ok && netCli.ExecutorSupportsNativeSteps(*runnerConfig)
}

// doJobRequest will execute the request for a new job, respecting an interruption
// caused by interrupt signals or process execution finalization.
//
// A graceful shutdown gives an already open request gracefulJobRequestWait to
// complete before cancelling it. GitLab transitions a job to running before
// the response reaches the runner, so cancelling a request right away can
// orphan a job that was just assigned to it. A forceful shutdown cancels the
// request immediately.
func (mr *RunCommand) doJobRequest(
	ctx context.Context,
	runner *common.RunnerConfig,
	sessionInfo *common.SessionInfo,
) (*spec.Job, bool) {
	ctx, cancelFn := context.WithCancel(ctx)
	defer cancelFn()

	go func() {
		interrupt := mr.runInterruptSignal
		var deadline <-chan time.Time
		var timer *time.Timer
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()

		for {
			select {
			case <-interrupt:
				interrupt = nil
				timer = time.NewTimer(gracefulJobRequestWait)
				deadline = timer.C
			case <-deadline:
				cancelFn()
				return
			case <-mr.forcefulShutdown:
				cancelFn()
				return
			case <-mr.runFinished:
				cancelFn()
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	return mr.network.RequestJob(ctx, *runner, sessionInfo)
}

// requeueRunner feeds the runners channel in a non-blocking way. This replicates the
// behavior of feedRunners and speeds-up jobs handling. But if the channel is full, the
// method just exits without blocking.
func (mr *RunCommand) requeueRunner(runner *common.RunnerConfig, runners chan *common.RunnerConfig) {
	runnerLog := mr.log().WithField("runner", runner.ShortDescription()).WithField("runner_name", runner.Name)

	// After a stop signal, an idle worker that hasn't stopped yet would pick
	// the runner up and open a new job request.
	if mr.stopSignal != nil {
		runnerLog.Debugln("Not requeueing the runner, stop signal received")
		return
	}

	select {
	case runners <- runner:
		runnerLog.Debugln("Requeued the runner")

	default:
		runnerLog.Debugln("Failed to requeue the runner")
	}
}

// updateWorkers, called periodically from run() is responsible for scaling the pool
// of workers. By worker we don't understand a `[[runners]]` entry, but a "slot" that will
// use one of the runners to request and handle a job.
// The size of the workers pool is controlled by `concurrent` setting. This method is responsible
// for the fact that `concurrent` defines the upper number of jobs that can be concurrently handled
// by GitLab Runner process.
func (mr *RunCommand) updateWorkers(workerIndex *int, startWorker chan int, stopWorker chan bool) os.Signal {
	config := mr.configfile.Config()
	concurrentLimit := config.Concurrent

	if concurrentLimit < 1 {
		mr.log().Fatalf(
			"Current configuration 'concurrent = %d' means that no jobs will be processed, see https://docs.gitlab.com/runner/configuration/advanced-configuration/#the-global-section",
			concurrentLimit,
		)
	}

	for mr.currentWorkers > concurrentLimit {
		// Too many workers. Trigger stop on one of them
		// or exit if termination signal was broadcasted.
		select {
		case stopWorker <- true:
		case signaled := <-mr.runInterruptSignal:
			return signaled
		}
		mr.currentWorkers--
		mr.runnerWorkerSlots.Set(float64(mr.currentWorkers))
	}

	for mr.currentWorkers < concurrentLimit {
		// Too few workers. Trigger a creation of a new one
		// or exit if termination signal was broadcasted.
		select {
		case startWorker <- *workerIndex:
		case signaled := <-mr.runInterruptSignal:
			return signaled
		}
		mr.currentWorkers++
		mr.runnerWorkerSlots.Set(float64(mr.currentWorkers))

		*workerIndex++
	}

	return nil
}

func (mr *RunCommand) stopWorkers(stopWorker chan bool) {
	for mr.currentWorkers > 0 {
		stopWorker <- true
		mr.currentWorkers--
		mr.runnerWorkerSlots.Set(float64(mr.currentWorkers))
	}
}

func (mr *RunCommand) updateConfig() os.Signal {
	select {
	case <-time.After(mr.reloadConfigInterval):
		err := mr.checkConfig()
		if err != nil {
			mr.log().WithError(err).Errorln("Failed to load config")
		}

	case <-mr.reloadSignal:
		err := mr.reloadConfig()
		if err != nil {
			mr.log().WithError(err).Errorln("Failed to load config")
		}

	case signaled := <-mr.runInterruptSignal:
		return signaled
	}

	return nil
}

func (mr *RunCommand) checkConfig() (err error) {
	info, err := os.Stat(mr.ConfigFile)
	if err != nil {
		return err
	}

	config := mr.configfile.Config()
	if !config.ModTime.Before(info.ModTime()) {
		return nil
	}

	err = mr.reloadConfig()
	if err != nil {
		mr.log().WithError(err).Errorln("Failed to load config")
		// don't reload the same file
		config.ModTime = info.ModTime()
		return
	}
	return nil
}

// Stop is the method implementing `github.com/kardianos/service`.`Interface`
// interface. It's responsible for triggering the process stop.
// First it starts a goroutine that starts broadcasting the interrupt signal (used to stop
// workers scaling goroutine).
// Next it triggers graceful shutdown, which will be handled only if a proper signal is used.
// At the end it triggers the forceful shutdown, which handles the forceful the process termination.
func (mr *RunCommand) Stop(_ service.Service) error {
	if mr.stopSignal == nil {
		mr.stopSignal = os.Interrupt
	}

	go mr.interruptRun()

	defer mr.usageLoggerClose()

	defer func() {
		if mr.sessionServer != nil {
			mr.sessionServer.Close()
		}
	}()

	// On Windows, we convert SIGTERM and SIGINT signals into a SIGQUIT.
	//
	// This enforces *graceful* termination on the first signal received, and a forceful shutdown
	// on the second.
	//
	// This slightly differs from other operating systems. On other systems, receiving a SIGQUIT
	// works the same way (gracefully) but receiving a SIGTERM and SIGQUIT always results
	// in an immediate forceful shutdown.
	//
	// This handling has to be different as SIGQUIT is not a signal the os/signal package translates
	// any Windows control concepts to.
	if runtime.GOOS == "windows" {
		mr.stopSignal = syscall.SIGQUIT
	}

	err := mr.handleGracefulShutdown()
	if err == nil {
		return nil
	}

	mr.log().
		WithError(err).
		Warning(`Graceful shutdown not finished properly. To gracefully clean up running plugins please use SIGQUIT (ctrl-\) instead of SIGINT (ctrl-c)`)

	err = mr.handleForcefulShutdown()
	if err == nil {
		return nil
	}

	mr.log().
		WithError(err).
		Warning("Forceful shutdown not finished properly")

	return err
}

// interruptRun broadcasts interrupt signal, which exits the workers
// scaling goroutine.
func (mr *RunCommand) interruptRun() {
	mr.log().Debug("Broadcasting interrupt signal")

	// Pump interrupt signal
	for {
		mr.runInterruptSignal <- mr.stopSignal
	}
}

// handleGracefulShutdown is responsible for handling the "graceful" strategy of exiting.
// It's executed only when specific signal is used to terminate the process.
// At this moment feedRunners() should exit and workers scaling is being terminated.
// This means that new jobs will be not requested. handleGracefulShutdown() will ensure that
// the process will not exit until `mr.runFinished` is closed, so all jobs were finished and
// all workers terminated. It may however exit if another signal - other than the gracefulShutdown
// signal - is received.
func (mr *RunCommand) handleGracefulShutdown() error {
	// We wait till we have a SIGQUIT
	for mr.stopSignal == syscall.SIGQUIT {
		mr.processStateTracker.SetGracefulShutdown()

		mr.log().
			WithField("StopSignal", mr.stopSignal).
			Warning("Starting graceful shutdown, waiting for builds to finish")

		// Wait for other signals to finish builds
		select {
		case mr.stopSignal = <-mr.stopSignals:
			// We received a new signal
			mr.log().WithField("stop-signal", mr.stopSignal).Warning("[handleGracefulShutdown] received stop signal")

		case <-mr.runFinished:
			// Everything finished we can exit now
			return nil
		}
	}

	return fmt.Errorf("received stop signal: %v", mr.stopSignal)
}

// handleForcefulShutdown is executed if handleGracefulShutdown exited with an error
// (which means that a signal forcing shutdown was used instead of the signal
// specific for graceful shutdown).
// It calls mr.abortAllBuilds which will broadcast abort signal which finally
// ends with jobs termination.
// Next it waits for one of the following events:
//  1. Another signal was sent to process, which is handled as force exit and
//     triggers exit of the method and finally process termination without
//     waiting for anything else.
//  2. ShutdownTimeout is exceeded. If waiting for shutdown will take more than
//     defined time, the process will be forceful terminated just like in the
//     case when second signal is sent.
//  3. mr.runFinished was closed, which means that all termination was done
//     properly.
//
// After this method exits, Stop returns it error and finally the
// `github.com/kardianos/service` service mechanism will finish
// process execution.
func (mr *RunCommand) handleForcefulShutdown() error {
	mr.processStateTracker.SetForcefulShutdown()
	mr.forcefulShutdownOnce.Do(func() { close(mr.forcefulShutdown) })

	mr.log().
		WithField("shutdown-timeout", mr.configfile.Config().GetShutdownTimeout()).
		WithField("StopSignal", mr.stopSignal).
		Warning("Starting forceful shutdown")

	go mr.abortAllBuilds()

	// Wait for graceful shutdown or abort after timeout
	for {
		select {
		case mr.stopSignal = <-mr.stopSignals:
			mr.log().WithField("stop-signal", mr.stopSignal).Warning("[handleForcefulShutdown] received stop signal")
			return fmt.Errorf("forced exit with stop signal: %v", mr.stopSignal)

		case <-time.After(mr.configfile.Config().GetShutdownTimeout()):
			return errors.New("shutdown timed out")

		case <-mr.runFinished:
			// Everything finished we can exit now
			return nil
		}
	}
}

// abortAllBuilds broadcasts abort signal, which ends with all currently executed
// jobs being interrupted and terminated.
func (mr *RunCommand) abortAllBuilds() {
	mr.log().Debug("Broadcasting job abort signal")

	// Pump signal to abort all current builds
	for {
		mr.abortBuilds <- mr.stopSignal
	}
}

func (mr *RunCommand) usageLoggerClose() {
	if prev := mr.loadUsageLogger(); prev != nil {
		mr.storeUsageLogger(nil)
		if err := prev.Close(); err != nil {
			mr.log().WithError(err).Error("Closing usage logger")
		}
	}
}

func (mr *RunCommand) Execute(_ *cli.Context) {
	err := process.EnsureSubprocessTerminationOnExit()
	if err != nil {
		logrus.WithError(err).Warn("Failed to wrap process in job object")
	}

	mr.configfile = configfile.New(mr.ConfigFile, configfile.WithAccessCollector())

	svcConfig := &service.Config{
		Name:        mr.ServiceName,
		DisplayName: mr.ServiceName,
		Description: defaultDescription,
		Arguments:   []string{"run"},
		Option: service.KeyValue{
			"RunWait": mr.runWait,
		},
	}

	svc, err := service_helpers.New(mr, svcConfig)
	if err != nil {
		logrus.WithError(err).
			Fatalln("Service creation failed")
	}

	if mr.Syslog {
		log.SetSystemLogger(logrus.StandardLogger(), svc)
	}

	mr.sentryLogHookMutex.Lock()
	logrus.AddHook(&mr.sentryLogHook)
	mr.sentryLogHookMutex.Unlock()

	logrus.AddHook(&mr.prometheusLogHook)

	err = svc.Run()
	if err != nil {
		logrus.WithError(err).
			Fatal("Service run failed")
	}
	if runErr := mr.runError.Load(); runErr != nil && *runErr != nil {
		logrus.WithError(*runErr).Error("Exiting non-zero after run failure")
		os.Exit(1)
	}
}

// runWait is the blocking mechanism for `github.com/kardianos/service`
// service. It's started after Start exited and should block the control flow. When it exits,
// then the Stop is executed and service shutdown should be handled.
// For Runner it waits for the stopSignal to be received by the process. When it will happen,
// it's saved in mr.stopSignal and runWait() exits, triggering the shutdown handling.
func (mr *RunCommand) runWait() {
	mr.log().Debugln("Waiting for stop signal")

	// Exit to execute Stop() on either an external stop signal or run()
	// aborting the process itself (boot-verify failure).
	select {
	case stopSignal := <-mr.stopSignals:
		mr.stopSignal = stopSignal
		mr.log().WithField("stop-signal", stopSignal).Warning("[runWait] received stop signal")
	case <-mr.abortRun.Done():
		mr.stopSignal = os.Interrupt
		mr.log().Warning("[runWait] run aborted, shutting down")
	}
}

// Describe implements prometheus.Collector.
func (mr *RunCommand) Describe(ch chan<- *prometheus.Desc) {
	ch <- concurrentDesc
	ch <- limitDesc

	mr.runnerWorkersFeeds.Describe(ch)
	mr.runnerWorkersFeedFailures.Describe(ch)
	mr.runnerWorkerSlots.Describe(ch)
	mr.runnerWorkerSlotOperations.Describe(ch)
	mr.runnerWorkerProcessingFailure.Describe(ch)
}

// Collect implements prometheus.Collector.
func (mr *RunCommand) Collect(ch chan<- prometheus.Metric) {
	config := mr.configfile.Config()

	// The concurrent setting is per manager, so label it with the manager's
	// system_id (as gitlab_runner_limit is) to keep the series from separate
	// manager processes distinct and summable across replicas.
	systemID := mr.configfile.SystemID()
	if systemID == "" {
		systemID = common.UnknownSystemID
	}
	ch <- prometheus.MustNewConstMetric(
		concurrentDesc,
		prometheus.GaugeValue,
		float64(config.Concurrent),
		systemID,
	)

	for _, runner := range config.Runners {
		ch <- prometheus.MustNewConstMetric(
			limitDesc,
			prometheus.GaugeValue,
			float64(runner.Limit),
			runner.ShortDescription(),
			runner.Name,
			runner.SystemID,
		)
	}

	mr.runnerWorkersFeeds.Collect(ch)
	mr.runnerWorkersFeedFailures.Collect(ch)
	mr.runnerWorkerSlots.Collect(ch)
	mr.runnerWorkerSlotOperations.Collect(ch)
	mr.runnerWorkerProcessingFailure.Collect(ch)
}

// countRequestConcurrencyBottlenecks counts runners that are potential long-polling
// bottlenecks due to request_concurrency=1. All runners are counted regardless of
// whether FF_USE_ADAPTIVE_REQUEST_CONCURRENCY is enabled: the adaptive AIMD algorithm
// clamps its effective concurrency to min(adaptiveLimit, GetRequestConcurrency()), so
// at request_concurrency=1 the ceiling and floor are both 1 and the flag has no effect.
//
// adaptiveDisabled is the count of bottlenecked runners (request_concurrency=1) that
// also have FF_USE_ADAPTIVE_REQUEST_CONCURRENCY explicitly turned off. The advisory note
// about the flag is only relevant for those runners; emitting it for non-bottlenecked
// runners with the flag off would be misleading.
func countRequestConcurrencyBottlenecks(runners []*common.RunnerConfig) (lowConcurrency, restrictive, adaptiveDisabled int) {
	for _, runner := range runners {
		if runner.GetRequestConcurrency() == 1 {
			lowConcurrency++
			if runner.Limit > 0 && runner.Limit <= 2 {
				restrictive++
			}
			if !runner.IsFeatureFlagOn(featureflags.UseAdaptiveRequestConcurrency) {
				adaptiveDisabled++
			}
		}
	}
	return lowConcurrency, restrictive, adaptiveDisabled
}

func (mr *RunCommand) checkConfigConcurrency(config *common.Config) {
	var warnings []string
	var solutions []string

	if config.Concurrent < len(config.Runners) {
		warnings = append(warnings, fmt.Sprintf(
			"Worker starvation bottleneck: 'concurrent' setting (%d) is less than number of runners (%d)",
			config.Concurrent, len(config.Runners)))
		solutions = append(solutions, fmt.Sprintf(
			"Increase 'concurrent' to at least %d (current: %d)",
			len(config.Runners)+1, config.Concurrent))
	}

	lowRequestConcurrencyRunners, restrictiveRunners, adaptiveDisabledBottlenecks := countRequestConcurrencyBottlenecks(config.Runners)

	if lowRequestConcurrencyRunners > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"Request bottleneck: %d runners have request_concurrency=1, causing job delays during long polling",
			lowRequestConcurrencyRunners))
		solutions = append(solutions, fmt.Sprintf(
			"Increase 'request_concurrency' to 2-4 for %d runners currently using request_concurrency=1",
			lowRequestConcurrencyRunners))
	}

	if restrictiveRunners > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"Build limit bottleneck: %d runners have low 'limit' settings (≤2) with request_concurrency=1",
			restrictiveRunners))
		solutions = append(solutions, fmt.Sprintf(
			"For %d runners with low limits: either increase 'limit' to 5+ or increase 'request_concurrency' to 2+",
			restrictiveRunners))
	}

	if len(warnings) > 0 {
		var warningMsg strings.Builder
		warningMsg.WriteString("CONFIGURATION: Long polling issues detected.\n")
		warningMsg.WriteString("Issues found:\n")
		for _, warning := range warnings {
			warningMsg.WriteString("  - " + warning + "\n")
		}
		warningMsg.WriteString("This can cause job delays matching your GitLab instance's long polling timeout.\n")
		warningMsg.WriteString("Recommended solutions:\n")
		for i, solution := range solutions {
			fmt.Fprintf(&warningMsg, "  %d. %s\n", i+1, solution)
		}
		if adaptiveDisabledBottlenecks > 0 {
			warningMsg.WriteString("Note: Raise 'request_concurrency' above 1 first; 'FF_USE_ADAPTIVE_REQUEST_CONCURRENCY' can then tune concurrency within that headroom. Turn it back on to use it.\n")
		}
		warningMsg.WriteString("This message will be printed each time the configuration is reloaded if the issues persist.\n")
		warningMsg.WriteString("See documentation: https://docs.gitlab.com/runner/configuration/advanced-configuration/#long-polling-issues")

		mr.log().Warning(warningMsg.String())
	}
}
