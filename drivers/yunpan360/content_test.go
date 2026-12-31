package yunpan360

import (
	"bytes"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/stretchr/testify/require"
)

func TestContentVerification(t *testing.T) {
	first := bytes.Repeat([]byte("x"), int(yunpanUploadChunkSize))
	data := append(first, []byte("tail")...)
	whole := utils.HashData(utils.SHA1, data)
	chunks := sha1HexString(utils.HashData(utils.SHA1, first) + utils.HashData(utils.SHA1, []byte("tail")))
	for _, value := range []string{whole, strings.ToUpper(chunks)} {
		obj := &YunpanObject{Object: model.Object{Size: int64(len(data)), HashInfo: parseHash(value)}}
		require.True(t, obj.MatchesContent(data))
		bad := bytes.Clone(data)
		bad[len(bad)-1] ^= 1
		require.False(t, obj.MatchesContent(bad))
		require.False(t, obj.MatchesContent(first))
	}
}
