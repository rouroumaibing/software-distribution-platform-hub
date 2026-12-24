package execmode

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestParsePullSecrets(t *testing.T) {
	require.Nil(t, parsePullSecrets(""), "empty env must yield no references")
	require.Equal(t,
		[]corev1.LocalObjectReference{{Name: "default-secret"}},
		parsePullSecrets("default-secret"),
	)
	require.Equal(t,
		[]corev1.LocalObjectReference{{Name: "a"}, {Name: "b"}},
		parsePullSecrets(" a, b ,,"), "trim segments and drop blanks",
	)
}
