package box

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// checkedImage compares each layer that is read from an image with the digests
// in its config. The image ID covers only the config, and all tenants share the
// unpacked images by ID.
type checkedImage struct {
	v1.Image
	want []v1.Hash
	read int
	err  error
}

func (i *checkedImage) Layers() ([]v1.Layer, error) {
	layers, err := i.Image.Layers()
	if err != nil {
		return nil, err
	}
	if len(layers) != len(i.want) {
		i.err = fmt.Errorf("the image has %d layers, but its config has %d", len(layers), len(i.want))
		return nil, i.err
	}
	out := make([]v1.Layer, len(layers))
	for n, l := range layers {
		out[n] = checkedLayer{l, i, i.want[n]}
	}
	return out, nil
}

// done fails unless every layer was read and has the digest in the config.
func (i *checkedImage) done() error {
	if i.err == nil && i.read != len(i.want) {
		return fmt.Errorf("read %d of %d layers", i.read, len(i.want))
	}
	return i.err
}

type checkedLayer struct {
	v1.Layer
	image *checkedImage
	want  v1.Hash
}

func (l checkedLayer) Uncompressed() (io.ReadCloser, error) {
	r, err := l.Layer.Uncompressed()
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	return &hashedReader{io.TeeReader(r, h), r, h, l}, nil
}

type hashedReader struct {
	io.Reader
	closer io.Closer
	hash   hash.Hash
	layer  checkedLayer
}

// Close reads what is left of the layer, and then compares its digest.
func (r *hashedReader) Close() error {
	_, err := io.Copy(io.Discard, r.Reader)
	if got := hex.EncodeToString(r.hash.Sum(nil)); err == nil && got != r.layer.want.Hex {
		err = fmt.Errorf("a layer has the digest %s, but the config has %s", got, r.layer.want.Hex)
	}
	r.layer.image.read++
	r.layer.image.err = errors.Join(r.layer.image.err, err)
	return errors.Join(err, r.closer.Close())
}

// registryCodes are the codes of registries that errors can contain.
var registryCodes = []transport.ErrorCode{
	transport.BlobUnknownErrorCode, transport.DeniedErrorCode, transport.ManifestUnknownErrorCode, transport.NameInvalidErrorCode,
	transport.NameUnknownErrorCode, transport.TooManyRequestsErrorCode, transport.UnauthorizedErrorCode, transport.UnsupportedErrorCode,
}

// withoutBody logs an error of pulling ref that contains a response, and
// returns one that doesn't. The admins of a tenant see the errors of its boxes,
// and can have the host request an address of its own network.
func withoutBody(ref string, err error) error {
	var short string
	if e, ok := errors.AsType[*transport.Error](err); ok {
		short = fmt.Sprintf("the registry answered %d %s", e.StatusCode, http.StatusText(e.StatusCode))
		for _, d := range e.Errors {
			if slices.Contains(registryCodes, d.Code) {
				short += ", " + string(d.Code)
			}
		}
	} else if err != nil && strings.Contains(err.Error(), "no token in bearer response") { // has no type
		short = "the registry's token server answered without a token"
	} else {
		return err
	}
	log.Printf("pull %s: %v", ref, err)
	return fmt.Errorf("pull %s: %s", ref, short)
}
