package delta

import (
	"errors"
	"io"
	"math"
)

const (
	varintPayloadBits     = 7
	varintPayloadMask     = 0x7f
	varintContinuationBit = 0x80
)

var errVarintOverflow = errors.New("svndiff integer overflow")

func appendVarint(destination []byte, value uint64) []byte {
	var encoded [maxEncodedVarintLen]byte
	position := len(encoded) - 1
	encoded[position] = byte(value & varintPayloadMask)
	for value >>= varintPayloadBits; value != 0; value >>= varintPayloadBits {
		position--
		encoded[position] = byte(value&varintPayloadMask) | varintContinuationBit
	}
	return append(destination, encoded[position:]...)
}

func readVarint(reader io.ByteReader) (uint64, error) {
	if reader == nil {
		return 0, io.ErrUnexpectedEOF
	}
	var value uint64
	for range maxEncodedVarintLen {
		current, err := reader.ReadByte()
		if err != nil {
			return 0, err
		}
		if value > math.MaxUint64>>varintPayloadBits {
			return 0, errVarintOverflow
		}
		value = value<<varintPayloadBits | uint64(current&varintPayloadMask)
		if current&varintContinuationBit == 0 {
			return value, nil
		}
	}
	return 0, errVarintOverflow
}

func consumeVarint(data []byte, position *int) (uint64, error) {
	if position == nil || *position < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	var value uint64
	for range maxEncodedVarintLen {
		if *position >= len(data) {
			return 0, io.ErrUnexpectedEOF
		}
		current := data[*position]
		*position++
		if value > math.MaxUint64>>varintPayloadBits {
			return 0, errVarintOverflow
		}
		value = value<<varintPayloadBits | uint64(current&varintPayloadMask)
		if current&varintContinuationBit == 0 {
			return value, nil
		}
	}
	return 0, errVarintOverflow
}
