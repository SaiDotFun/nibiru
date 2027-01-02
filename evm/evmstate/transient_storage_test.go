package evmstate_test

import (
	"math/big"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
)

// TestTransientStorageExplicitZeroAndAbsentSlots verifies StateDB transient
// storage semantics across explicit-zero writes, absent slots, nested
// snapshots, partial reverts, and contract isolation.
func TestTransientStorageExplicitZeroAndAbsentSlots(t *testing.T) {
	deps := evmtest.NewTestDeps()
	sdb := deps.NewStateDB()

	addr1 := gethcommon.HexToAddress("0x0000000000000000000000000000000000001001")
	addr2 := gethcommon.HexToAddress("0x0000000000000000000000000000000000001002")
	k1 := gethcommon.Hash{31: 1}
	k2 := gethcommon.Hash{31: 2}
	k3 := gethcommon.Hash{31: 3}
	v1 := gethcommon.Hash{31: 0x11}
	v2 := gethcommon.Hash{31: 0x22}
	v3 := gethcommon.Hash{31: 0x33}
	zero := gethcommon.Hash{}

	// Absent slots read zero.
	require.Equal(t, zero, sdb.GetTransientState(addr1, k1))
	require.Equal(t, zero, sdb.GetTransientState(addr2, k1))

	// Outer frame sets k1=v1, k2=v2 on addr1, k1=v1 on addr2, and explicit zero on k3.
	sdb.SetTransientState(addr1, k1, v1)
	sdb.SetTransientState(addr1, k2, v2)
	sdb.SetTransientState(addr1, k3, zero)
	sdb.SetTransientState(addr2, k1, v1)

	snapOuter := sdb.Snapshot()

	// Middle frame clears k1 on addr1 to explicit zero, leaves k2 absent in this
	// layer, and leaves addr2 untouched.
	sdb.SetTransientState(addr1, k1, zero)
	require.Equal(t, zero, sdb.GetTransientState(addr1, k1), "cleared slot reads zero")
	require.Equal(t, v2, sdb.GetTransientState(addr1, k2), "untouched slot falls through to outer snapshot")
	require.Equal(t, zero, sdb.GetTransientState(addr1, k3), "explicit zero slot remains zero")
	require.Equal(t, v1, sdb.GetTransientState(addr2, k1), "clearing addr1 does not affect addr2")

	// Snapshot after explicit-zero clear, then write and revert inside a deeper frame.
	snapCleared := sdb.Snapshot()
	require.Equal(t, zero, sdb.GetTransientState(addr1, k1), "cleared slot stays zero after nested snapshot")
	require.Equal(t, v2, sdb.GetTransientState(addr1, k2), "absent slot in deeper frames still reads outer value")

	sdb.SetTransientState(addr1, k1, v3)
	sdb.SetTransientState(addr1, k3, v3)
	require.Equal(t, v3, sdb.GetTransientState(addr1, k1))
	require.Equal(t, v3, sdb.GetTransientState(addr1, k3))

	// Reverting the inner write must restore the middle frame's explicit zero,
	// not fall through to the outer frame's v1.
	sdb.RevertToSnapshot(snapCleared)
	require.Equal(t, zero, sdb.GetTransientState(addr1, k1), "revert to cleared snapshot keeps explicit zero")
	require.Equal(t, zero, sdb.GetTransientState(addr1, k3), "revert restores outer explicit zero")
	require.Equal(t, v2, sdb.GetTransientState(addr1, k2))
	require.Equal(t, v1, sdb.GetTransientState(addr2, k1))

	// Reverting the middle frame restores the outer frame's v1.
	sdb.RevertToSnapshot(snapOuter)
	require.Equal(t, v1, sdb.GetTransientState(addr1, k1), "revert to outer snapshot restores v1")
	require.Equal(t, v2, sdb.GetTransientState(addr1, k2))
	require.Equal(t, zero, sdb.GetTransientState(addr1, k3))
	require.Equal(t, v1, sdb.GetTransientState(addr2, k1))
}

// TestEIP1153DisabledByDefault verifies that TLOAD and TSTORE are each rejected
// under Nibiru's default chain config and EVM params (CancunTime == nil,
// ExtraEIPs == []).
func TestEIP1153DisabledByDefault(t *testing.T) {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	k := deps.EvmKeeper

	params := k.GetParams(ctx)
	require.Empty(t, params.ExtraEIPs)
	require.Nil(t, evm.EthereumConfig(k.EthChainID(ctx)).CancunTime)

	cases := []struct {
		name      string
		addr      gethcommon.Address
		code      []byte
		wantError string
	}{
		{
			name: "TLOAD",
			addr: gethcommon.HexToAddress("0x0000000000000000000000000000000000002001"),
			// PUSH1 0, TLOAD, STOP
			code:      []byte{byte(vm.PUSH1), 0, byte(vm.TLOAD), byte(vm.STOP)},
			wantError: "invalid opcode: TLOAD",
		},
		{
			name: "TSTORE",
			addr: gethcommon.HexToAddress("0x0000000000000000000000000000000000002003"),
			// PUSH1 1, PUSH1 0, TSTORE, STOP
			code:      []byte{byte(vm.PUSH1), 1, byte(vm.PUSH1), 0, byte(vm.TSTORE), byte(vm.STOP)},
			wantError: "invalid opcode: TSTORE",
		},
	}

	sdb := deps.NewStateDB()
	for _, tc := range cases {
		sdb.SetCode(tc.addr, tc.code)
	}
	sdb.Commit()
	deps.Commit()

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := tc.addr
			msg := core.Message{
				From:      deps.Sender.EthAddr,
				To:        &addr,
				Nonce:     uint64(i),
				Value:     big.NewInt(0),
				GasLimit:  100_000,
				GasPrice:  big.NewInt(0),
				GasFeeCap: big.NewInt(0),
				GasTipCap: big.NewInt(0),
			}
			callSDB := k.NewSDB(ctx, k.TxConfig(ctx, gethcommon.Hash{byte(i + 1)}))
			evmObj := k.NewEVM(ctx, msg, k.GetEVMConfig(ctx), nil, callSDB)
			resp, err := k.ApplyEvmMsg(msg, evmObj, true)
			require.NoError(t, err)
			require.Equal(t, tc.wantError, resp.VmError)
		})
	}
}

// TestEIP1153NestedCallsWriteClearAndRevert executes real TSTORE/TLOAD
// bytecodes with EIP-1153 enabled in ExtraEIPs, verifying nested calls that:
//  1. set a transient slot in the outer frame,
//  2. clear the slot in a reverting inner call (outer value restored),
//  3. clear the slot in a succeeding inner call, read it from a deeper nested
//     call, overwrite and revert in another deeper call, and verify the outer
//     frame observes the cleared zero rather than the stale pre-clear value.
func TestEIP1153NestedCallsWriteClearAndRevert(t *testing.T) {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	k := deps.EvmKeeper

	params := k.GetParams(ctx)
	params.ExtraEIPs = []int64{1153}
	require.NoError(t, k.SetParams(ctx, params))

	contractAddr := gethcommon.HexToAddress("0x0000000000000000000000000000000000002002")
	sdb := deps.NewStateDB()
	sdb.SetCode(contractAddr, buildTransientTestContract())
	sdb.Commit()
	deps.Commit()

	call := func(mode byte, nonce uint64) []byte {
		data := make([]byte, 32)
		data[31] = mode
		msg := core.Message{
			From:      deps.Sender.EthAddr,
			To:        &contractAddr,
			Nonce:     nonce,
			Value:     big.NewInt(0),
			GasLimit:  500_000,
			GasPrice:  big.NewInt(0),
			GasFeeCap: big.NewInt(0),
			GasTipCap: big.NewInt(0),
			Data:      data,
		}
		txSDB := k.NewSDB(ctx, k.TxConfig(ctx, gethcommon.BigToHash(big.NewInt(int64(nonce+10)))))
		evmObj := k.NewEVM(ctx, msg, k.GetEVMConfig(ctx), nil, txSDB)
		resp, err := k.ApplyEvmMsg(msg, evmObj, true)
		require.NoError(t, err)
		require.Empty(t, resp.VmError)
		return resp.Ret
	}

	// Mode 5 runs the full nested write/clear/revert scenario in one tx and
	// returns 6 32-byte words:
	//   [0] r1: TLOAD(0) right after outer TSTORE(0, 0x2a) -> 0x2a
	//   [1] r2: TLOAD(0) after reverting inner TSTORE(0, 0) -> 0x2a
	//   [2] r3: TLOAD(0) in deeper nested call after inner TSTORE(0, 0) -> 0
	//   [3] r4: TLOAD(0) in inner call after reverting deeper TSTORE(0, 0x99) -> 0
	//   [4] r5: TLOAD(0) in outer call after inner clear returned -> 0
	//   [5] r6: TLOAD(1) nonzero sentinel left at end of tx -> 0x7b
	ret := call(5, 0)
	require.Len(t, ret, 6*32)
	word := func(i int) *big.Int {
		return new(big.Int).SetBytes(ret[i*32 : (i+1)*32])
	}
	require.Equal(t, int64(0x2a), word(0).Int64(), "r1: outer write")
	require.Equal(t, int64(0x2a), word(1).Int64(), "r2: reverted inner clear restores outer value")
	require.Equal(t, int64(0), word(2).Int64(), "r3: deeper nested read after clear sees zero")
	require.Equal(t, int64(0), word(3).Int64(), "r4: reverted deeper write preserves cleared zero")
	require.Equal(t, int64(0), word(4).Int64(), "r5: outer frame sees committed clear as zero")
	require.Equal(t, int64(0x7b), word(5).Int64(), "r6: nonzero sentinel present at end of tx")

	// Mode 1 reads slot 1 (where mode 5 left nonzero sentinel 0x7b) in a fresh
	// transaction, proving transient storage resets across transactions.
	retNextTx := call(1, 1)
	require.Len(t, retNextTx, 32)
	require.Equal(t, int64(0), new(big.Int).SetBytes(retNextTx).Int64(), "sentinel slot resets across transactions")
}

// tinyAsm assembles simple EVM bytecode with 2-byte PUSH2 jump labels.
type tinyAsm struct {
	code   []byte
	labels map[string]int
	fixups []struct {
		pos   int
		label string
	}
}

func newTinyAsm() *tinyAsm {
	return &tinyAsm{labels: make(map[string]int)}
}

func (a *tinyAsm) op(ops ...vm.OpCode) {
	for _, op := range ops {
		a.code = append(a.code, byte(op))
	}
}

func (a *tinyAsm) push1(v byte) {
	a.code = append(a.code, byte(vm.PUSH1), v)
}

func (a *tinyAsm) push2(v uint16) {
	a.code = append(a.code, byte(vm.PUSH2), byte(v>>8), byte(v))
}

func (a *tinyAsm) label(name string) {
	a.labels[name] = len(a.code)
	a.op(vm.JUMPDEST)
}

func (a *tinyAsm) jumpI(label string) {
	a.code = append(a.code, byte(vm.PUSH2), 0, 0)
	a.fixups = append(a.fixups, struct {
		pos   int
		label string
	}{pos: len(a.code) - 2, label: label})
	a.op(vm.JUMPI)
}

func (a *tinyAsm) bytes() []byte {
	for _, f := range a.fixups {
		target, ok := a.labels[f.label]
		if !ok {
			panic("unknown label: " + f.label)
		}
		a.code[f.pos] = byte(target >> 8)
		a.code[f.pos+1] = byte(target)
	}
	return a.code
}

// emitSelfCallExpect emits CALL(gas, ADDRESS, 0, argOffset=0x00, argSize=0x20, retOffset, retSize)
// after storing mode at mem[0x00..0x20], and reverts if the CALL status != expectOK.
func (a *tinyAsm) emitSelfCallExpect(mode byte, expectOK byte, retOffset uint16, retSize byte, okLabel string) {
	a.push1(mode)
	a.push1(0x00)
	a.op(vm.MSTORE)
	a.push1(retSize)
	a.push2(retOffset)
	a.push1(0x20)
	a.push1(0x00)
	a.push1(0x00)
	a.op(vm.ADDRESS, vm.GAS, vm.CALL)
	a.push1(expectOK)
	a.op(vm.EQ)
	a.jumpI(okLabel)
	a.push1(0)
	a.push1(0)
	a.op(vm.REVERT)
	a.label(okLabel)
}

func buildTransientTestContract() []byte {
	a := newTinyAsm()

	// Dispatch on CALLDATALOAD(0)
	dispatch := func(mode byte, label string) {
		a.push1(0x00)
		a.op(vm.CALLDATALOAD)
		a.push1(mode)
		a.op(vm.EQ)
		a.jumpI(label)
	}
	dispatch(0, "mode0_read")
	dispatch(1, "mode1_read_slot1")
	dispatch(2, "mode2_clear_and_nest")
	dispatch(3, "mode3_write_revert")
	dispatch(4, "mode4_clear_revert")
	dispatch(5, "mode5_driver")
	a.push1(0)
	a.push1(0)
	a.op(vm.REVERT)

	// mode 0: return TLOAD(0) (32 bytes)
	a.label("mode0_read")
	a.push1(0)
	a.op(vm.TLOAD)
	a.push1(0x20)
	a.op(vm.MSTORE)
	a.push1(0x20)
	a.push1(0x20)
	a.op(vm.RETURN)

	// mode 1: return TLOAD(1) (32 bytes)
	a.label("mode1_read_slot1")
	a.push1(1)
	a.op(vm.TLOAD)
	a.push1(0x20)
	a.op(vm.MSTORE)
	a.push1(0x20)
	a.push1(0x20)
	a.op(vm.RETURN)

	// mode 2: TSTORE(0, 0), nested read (mode 0) -> mem[0x100],
	// nested write+revert (mode 3), TLOAD(0) -> mem[0x120], return 64 bytes.
	a.label("mode2_clear_and_nest")
	a.push1(0)
	a.push1(0)
	a.op(vm.TSTORE)
	a.emitSelfCallExpect(0, 1, 0x100, 0x20, "mode2_after_read")
	a.emitSelfCallExpect(3, 0, 0x00, 0x00, "mode2_after_write_revert")
	a.push1(0)
	a.op(vm.TLOAD)
	a.push2(0x120)
	a.op(vm.MSTORE)
	a.push1(0x40)
	a.push2(0x100)
	a.op(vm.RETURN)

	// mode 3: TSTORE(0, 0x99), REVERT(0, 0)
	a.label("mode3_write_revert")
	a.push1(0x99)
	a.push1(0)
	a.op(vm.TSTORE)
	a.push1(0)
	a.push1(0)
	a.op(vm.REVERT)

	// mode 4: TSTORE(0, 0), REVERT(0, 0)
	a.label("mode4_clear_revert")
	a.push1(0)
	a.push1(0)
	a.op(vm.TSTORE)
	a.push1(0)
	a.push1(0)
	a.op(vm.REVERT)

	// mode 5: full nested write/clear/revert driver returning 6 words at mem[0x100..0x1c0]
	a.label("mode5_driver")
	// TSTORE(0, 0x2a) and leave nonzero sentinel TSTORE(1, 0x7b)
	a.push1(0x2a)
	a.push1(0)
	a.op(vm.TSTORE)
	a.push1(0x7b)
	a.push1(1)
	a.op(vm.TSTORE)
	// r1 -> mem[0x100]
	a.push1(0)
	a.op(vm.TLOAD)
	a.push2(0x100)
	a.op(vm.MSTORE)
	// call mode 4 (clear and revert)
	a.emitSelfCallExpect(4, 0, 0x00, 0x00, "mode5_after_clear_revert")
	// r2 -> mem[0x120]
	a.push1(0)
	a.op(vm.TLOAD)
	a.push2(0x120)
	a.op(vm.MSTORE)
	// call mode 2 (clear, nested read -> r3 at 0x140, reverted write -> r4 at 0x160)
	a.emitSelfCallExpect(2, 1, 0x140, 0x40, "mode5_after_clear_nest")
	// r5 -> mem[0x180]
	a.push1(0)
	a.op(vm.TLOAD)
	a.push2(0x180)
	a.op(vm.MSTORE)
	// r6 -> mem[0x1a0] (verify sentinel slot 1 is still nonzero before tx ends)
	a.push1(1)
	a.op(vm.TLOAD)
	a.push2(0x1a0)
	a.op(vm.MSTORE)
	// return 6 * 32 = 0xc0 bytes from 0x100
	a.push1(0xc0)
	a.push2(0x100)
	a.op(vm.RETURN)

	return a.bytes()
}
