package codec

// NewDecoderOn is NewDecoder on the device type or software decoder that a
// Capability names, for a machine that decodes on several.
func NewDecoderOn(cfg DecoderConfig, name string) (*Decoder, error) {
	for _, hw := range hardwareDecodeDevices() {
		if hw == name {
			return openDecoder(cfg, []string{hw})
		}
	}
	return openDecoder(cfg, nil)
}
