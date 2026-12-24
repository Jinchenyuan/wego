package transport

type NetType uint8

const (
	HTTP NetType = iota + 1
	TCP
	_ // Preserve the numeric value of WEGO_RPC.
	WEGO_RPC
)
