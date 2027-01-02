package client

import (
	"lux.network/zap"
)

// encodeTestResponseFrame builds the ZAP envelope frame that the
// production zap.Node would return from a server handler. Kept in the
// test file so the production file carries no test-only code paths.
func encodeTestResponseFrame(opcode uint16, status uint32, detail string, body []byte) []byte {
	b := zap.NewBuilder(len(body) + envelopeObjectSize + 64)
	obj := b.StartObject(envelopeObjectSize)
	obj.SetBytes(envelopeBody, body)
	obj.SetUint32(envelopeStatus, status)
	if detail != "" {
		obj.SetBytes(envelopeError, []byte(detail))
	}
	obj.FinishAsRoot()
	return b.FinishWithFlags(uint16(opcode) << 8)
}

// decodeStubRequestBody decodes the typed body a client call handed the
// transport (the envelope is applied inside zapTransport.Call).
func decodeStubRequestBody(body []byte, out Message) error {
	return Decode(body, out)
}
