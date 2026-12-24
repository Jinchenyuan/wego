package remote

import "github.com/Jinchenyuan/wego/rpc"

type Error = rpc.Error

func NewError(code, message string) *Error { return rpc.NewError(code, message) }
func FromError(err error) *Error           { return rpc.FromError(err) }
