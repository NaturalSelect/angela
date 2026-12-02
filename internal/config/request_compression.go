package config

type RequestEncoding string

const (
	RequestEncodingGzip    RequestEncoding = "gzip"
	RequestEncodingBrotli  RequestEncoding = "br"
	RequestEncodingZstd    RequestEncoding = "zstd"
	RequestEncodingDeflate RequestEncoding = "deflate"
)

// RequestCompression asks for a provider's JSON request bodies to be
// compressed with one Content-Encoding.
type RequestCompression struct {
	Encoding RequestEncoding `json:"encoding" jsonschema:"description=Content-Encoding put on request bodies of at least 1 KB; the server must be able to read it,enum=gzip,enum=br,enum=zstd,enum=deflate"`
	Level    string          `json:"level,omitempty" jsonschema:"description=Compression level in the encoding's own terms: 1 to 9 for gzip and deflate (default 6); 0 to 11 for br (default 4); fastest or default or better or best for zstd (default default)"`
}
