package math

import (
	"testing"

	"github.com/stretchr/testify/suite"
)

type uintInternalTestSuite struct {
	suite.Suite
}

func TestUintInternalTestSuite(t *testing.T) {
	suite.Run(t, new(uintInternalTestSuite))
}

func (s *uintInternalTestSuite) SetupSuite() {
	s.T().Parallel()
}

func (s *uintInternalTestSuite) TestUintSize() {
	x := Uint{i: nil}
	s.Require().Equal(1, x.Size())
	x = NewUint(0)
	s.Require().Equal(1, x.Size())
	x = NewUint(10)
	s.Require().Equal(2, x.Size())
	x = NewUint(100)
	s.Require().Equal(3, x.Size())
}
