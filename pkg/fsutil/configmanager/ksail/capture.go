package configmanager

import (
	"bytes"
	"fmt"

	"github.com/spf13/viper"
)

// capturingDecoder keeps the content that Viper decodes, so KSail knows exactly which content of the config
// file is applied. A second read could find a changed file, or wait forever for a pipe.
type capturingDecoder struct {
	content []byte
}

// Decoder implements viper.DecoderRegistry.
func (c *capturingDecoder) Decoder(format string) (viper.Decoder, error) {
	decoder, err := viper.NewCodecRegistry().Decoder(format)
	if err != nil {
		return nil, fmt.Errorf("find decoder: %w", err)
	}

	return decoderFunc(func(content []byte, values map[string]any) error {
		c.content = bytes.Clone(content)

		return decoder.Decode(content, values)
	}), nil
}

type decoderFunc func(content []byte, values map[string]any) error

// Decode implements viper.Decoder.
func (d decoderFunc) Decode(content []byte, values map[string]any) error {
	return d(content, values)
}
