//go:build !linux

package main

import (
	"fmt"
	"net"
)

func pairUnprivileged(request pairRequest) (pairResult, error) {
	conn, err := listenICMP("udp4")
	if err != nil {
		return pairResult{}, fmt.Errorf("open icmp socket: %w", err)
	}
	defer conn.Close()
	return exchangePair(conn, &net.UDPAddr{IP: request.target}, request)
}
