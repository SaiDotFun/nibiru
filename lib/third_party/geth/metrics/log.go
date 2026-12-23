package metrics

type Logger interface {
	Printf(format string, v ...interface{})
}
