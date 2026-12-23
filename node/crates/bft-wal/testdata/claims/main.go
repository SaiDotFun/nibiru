// Writes the claims of peers to a consensus log, in the file that its argument
// names. Go's reader reads each claim and Go's writer writes it again. From the
// repository root:
//
//	go run ./node/crates/bft-wal/testdata/claims node/crates/bft-wal/testdata/claims.wal
package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	cons "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/consensus"
	pb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	block := pb.BlockID{
		Hash:          bytes.Repeat([]byte{1}, 32),
		PartSetHeader: pb.PartSetHeader{Total: 3, Hash: bytes.Repeat([]byte{2}, 32)},
	}
	var out bytes.Buffer
	for _, claim := range []cons.VoteSetMaj23{
		{Height: 1, Round: 2, Type: pb.PrevoteType, BlockID: block},
		{Height: 1, Round: 2, Type: pb.PrecommitType}, // for nil
	} {
		info := cons.MsgInfo{PeerID: "peer"}
		info.Msg.Sum = &cons.Message_VoteSetMaj23{VoteSetMaj23: &claim}
		record := cons.TimedWALMessage{
			Time: time.Unix(1_700_000_000, 5).UTC(),
			Msg:  &cons.WALMessage{Sum: &cons.WALMessage_MsgInfo{MsgInfo: &info}},
		}
		data, err := record.Marshal()
		check(err)
		var log []byte
		log = binary.BigEndian.AppendUint32(log, crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
		log = binary.BigEndian.AppendUint32(log, uint32(len(data)))
		log = append(log, data...)

		read, err := consensus.NewWALDecoder(bytes.NewReader(log)).Decode()
		check(err)
		check(consensus.NewWALEncoder(&out).Encode(read))
	}
	check(os.WriteFile(os.Args[1], out.Bytes(), 0o644))
}
