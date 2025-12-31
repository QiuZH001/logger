package logger

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/rs/zerolog/pkgerrors"
	"gopkg.in/natefinch/lumberjack.v2"
)

var (
	logMu             sync.RWMutex
	multiLevelWriter  zerolog.LevelWriter
	lumberjackWriters map[string]*lumberjack.Logger
	currentDate       atomic.Value
	closed            chan struct{}
	DateFormat        = "2006-01-02"
	TimeFormat        = "2006-01-02 15:04:05"
)

// initLogger 初始化日志系统
func initLogger(config Config) error {
	// 初始化当前日期
	currentDate.Store(time.Now().Format(DateFormat))
	// 初始化关闭信号通道
	closed = make(chan struct{})
	// 设置日志格式
	zerolog.TimeFieldFormat = time.RFC3339
	zerolog.ErrorStackMarshaler = pkgerrors.MarshalStack

	// 设置日志级别
	setLogLevel(config.Level)

	// 如果 LevelFiles 为空，使用默认 info 文件
	if config.LevelFiles.IsEmpty() {
		config.LevelFiles = LevelFiles{
			{Level: INFO, Path: "logs/info.log"},
		}
	}

	// 创建所有日志文件目录
	for _, filePath := range config.LevelFiles.GetPaths() {
		if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
			return err
		}
	}

	setWriter(config)

	go checkDateChange(config)

	return nil
}

func setWriter(config Config) {
	logMu.Lock()
	defer logMu.Unlock()

	cleanupOldWriters()

	lumberjackWriters = make(map[string]*lumberjack.Logger)
	var writers []io.Writer

	// 构建已配置的等级集合
	configuredLevels := make(map[zerolog.Level]bool)
	for _, entry := range config.LevelFiles {
		configuredLevels[parseLevel(entry.Level)] = true
	}

	for _, entry := range config.LevelFiles {
		lj, err := createLumberjackWriter(entry.Path, config)
		if err != nil {
			panic("logger: failed to create writer for " + entry.Level + ": " + err.Error())
		}
		lumberjackWriters[entry.Level] = lj

		wrapped := wrapConsoleWriter(lj)
		level := parseLevel(entry.Level)

		// 创建过滤特定等级的 writer
		filtered := &levelFilterWriter{
			level:            level,
			configuredLevels: configuredLevels,
			Writer:           wrapped,
		}
		writers = append(writers, filtered)
	}

	if config.Console {
		consoleWriter := &zerolog.ConsoleWriter{
			Out:        os.Stdout,
			TimeFormat: TimeFormat,
		}
		writers = append(writers, consoleWriter)
	}

	multiLevelWriter = zerolog.MultiLevelWriter(writers...)
	log.Logger = zerolog.New(multiLevelWriter).With().Timestamp().Caller().Logger()
}

// cleanupOldWriters 清理旧的 writers
func cleanupOldWriters() {
	if lumberjackWriters != nil {
		closeAllWriters()
	}
}

// levelFilterWriter 写入指定等级的日志，支持级别降级
type levelFilterWriter struct {
	level            zerolog.Level
	configuredLevels map[zerolog.Level]bool // 已配置的文件等级
	io.Writer
}

func (w *levelFilterWriter) WriteLevel(level zerolog.Level, p []byte) (n int, err error) {
	// 完全匹配
	if level == w.level {
		return w.Writer.Write(p)
	}

	// 其他规则
	switch w.level {
	case zerolog.InfoLevel:
		// 没有配置就写入 INFO
		if !w.configuredLevels[level] {
			return w.Writer.Write(p)
		}
	case zerolog.ErrorLevel:
		// FATAL 没配置 同时写入 ERROR
		if level == zerolog.FatalLevel && !w.configuredLevels[level] {
			return w.Writer.Write(p)
		}
	}
	return len(p), nil
}

// createLumberjackWriter 创建 lumberjack writer
func createLumberjackWriter(filePath string, config Config) (*lumberjack.Logger, error) {
	return &lumberjack.Logger{
		Filename:   filePath,
		MaxSize:    config.MaxSize,
		MaxBackups: config.MaxBackups,
		MaxAge:     config.MaxAge,
		Compress:   config.Compress,
	}, nil
}

// wrapConsoleWriter 包装 ConsoleWriter
func wrapConsoleWriter(w io.Writer) io.Writer {
	return &zerolog.ConsoleWriter{
		Out:        w,
		TimeFormat: TimeFormat,
		NoColor:    true,
	}
}

// parseLevel 解析等级名称到 zerolog.Level
func parseLevel(levelName string) zerolog.Level {
	switch levelName {
	case "debug", "DEBUG":
		return zerolog.DebugLevel
	case "info", "INFO":
		return zerolog.InfoLevel
	case "warn", "WARN":
		return zerolog.WarnLevel
	case "error", "ERROR":
		return zerolog.ErrorLevel
	case "fatal", "FATAL":
		return zerolog.FatalLevel
	default:
		return zerolog.InfoLevel
	}
}

// closeAllWriters 关闭所有 writer
func closeAllWriters() {
	for levelName, lj := range lumberjackWriters {
		if err := lj.Close(); err != nil {
			log.Logger.Err(err).Str("level", levelName).Msg("failed to close lumberjack writer")
		}
	}
	lumberjackWriters = nil
}

func checkDateChange(config Config) {
	now := time.Now()
	next := getNextDay(now)
	ticker := time.NewTicker(next.Sub(now))
	defer ticker.Stop()
	for {
		select {
		case <-closed:
			return
		case <-ticker.C:
			date := time.Now().Format(DateFormat)
			if date != currentDate.Load().(string) {
				currentDate.Swap(date)
				rotateAllFiles(config)
			}
			now = time.Now()
			next = getNextDay(now)
			ticker.Reset(next.Sub(now))
		}
	}
}

// rotateAllFiles 轮转所有日志文件
func rotateAllFiles(config Config) {
	for i := 0; i < 3; i++ {
		var lastErr error
		for levelName, lj := range lumberjackWriters {
			if err := lj.Rotate(); err != nil {
				lastErr = err
				log.Logger.Err(err).Str("level", levelName).Msg("Failed to rotate log file")
			}
		}
		if lastErr != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		setWriter(config)
		log.Logger.Info().Msg("Log files rotated by date")
		break
	}
}

func getNextDay(ti time.Time) time.Time {
	return time.Date(ti.Year(), ti.Month(), ti.Day(), 0, 0, 0, 0, ti.Location()).AddDate(0, 0, 1)
}

// L 返回全局 logger
func L() zerolog.Logger {
	return log.Logger
}

// ========== 便捷方法，兼容旧代码 ==========
// 建议新代码使用 With().Str()...Msg() 方式

func Info() *zerolog.Event {
	return log.Logger.Info()
}

func Debug() *zerolog.Event {
	return log.Logger.Debug()
}

func Error() *zerolog.Event {
	return log.Logger.Error()
}

func Warn() *zerolog.Event {
	return log.Logger.Warn()
}

func Fatal() *zerolog.Event {
	return log.Logger.Fatal()
}

// Err 直接记录错误
func Err(err error) *zerolog.Event {
	return log.Logger.Err(err)
}

// Close 关闭日志
func Close() {
	select {
	case closed <- struct{}{}:
	default:
	}

	if len(lumberjackWriters) > 0 {
		closeAllWriters()
	}
}
