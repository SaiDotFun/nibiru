package slashing

import (
	"context"
	"encoding/hex"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/dbadapter"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/address"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

// pageSize is the most records the contract returns in one query.
const pageSize = 1_000

type contractParams struct {
	SignedBlocksWindow      int64             `json:"signed_blocks_window,string"`
	MinSignedPerWindow      sdkmath.LegacyDec `json:"min_signed_per_window"`
	DowntimeJailDurationNs  int64             `json:"downtime_jail_duration_ns,string"`
	SlashFractionDoubleSign sdkmath.LegacyDec `json:"slash_fraction_double_sign"`
	SlashFractionDowntime   sdkmath.LegacyDec `json:"slash_fraction_downtime"`
}

type signingInfo struct {
	Address string `json:"address"`
	Info    struct {
		StartHeight         int64       `json:"start_height,string"`
		IndexOffset         int64       `json:"index_offset,string"`
		JailedUntilNs       sdkmath.Int `json:"jailed_until_ns"`
		Tombstoned          bool        `json:"tombstoned"`
		MissedBlocksCounter int64       `json:"missed_blocks_counter,string"`
	} `json:"info"`
}

func (s signingInfo) native() slashingtypes.ValidatorSigningInfo {
	return slashingtypes.ValidatorSigningInfo{
		Address: s.Address, StartHeight: s.Info.StartHeight, IndexOffset: s.Info.IndexOffset,
		JailedUntil: fromNanoseconds(s.Info.JailedUntilNs), Tombstoned: s.Info.Tombstoned,
		MissedBlocksCounter: s.Info.MissedBlocksCounter,
	}
}

func (e equivocation) native() *evidencetypes.Equivocation {
	return &evidencetypes.Equivocation{
		Height: e.Height, Time: fromNanoseconds(e.TimeNs), Power: e.Power,
		ConsensusAddress: sdk.ConsAddress(e.ConsensusAddress).String(),
	}
}

// Server answers with the contract when it is active, and otherwise passes
// the request to the native server.
type Server struct {
	contract  Contract
	authority string
	msgs      slashingtypes.MsgServer
	queries   slashingtypes.QueryServer
}

var (
	_ slashingtypes.MsgServer   = Server{}
	_ slashingtypes.QueryServer = Server{}
	_ evidencetypes.QueryServer = EvidenceServer{}
)

func NewServer(contract Contract, authority string, msgs slashingtypes.MsgServer, queries slashingtypes.QueryServer) Server {
	return Server{contract, authority, msgs, queries}
}

func (s Server) Unjail(goCtx context.Context, msg *slashingtypes.MsgUnjail) (*slashingtypes.MsgUnjailResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.msgs.Unjail(goCtx, msg)
	}
	operator, err := sdk.ValAddressFromBech32(msg.ValidatorAddr)
	if err != nil {
		return nil, err
	}
	// The operator signed the message, and its account has the same bytes.
	if err := s.contract.execute(ctx, sdk.AccAddress(operator), "unjail", struct{}{}); err != nil {
		return nil, nativeError(err)
	}
	return &slashingtypes.MsgUnjailResponse{}, nil
}

func (s Server) UpdateParams(goCtx context.Context, msg *slashingtypes.MsgUpdateParams) (*slashingtypes.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.msgs.UpdateParams(goCtx, msg)
	}
	if s.authority != msg.Authority {
		return nil, sdkioerrors.Wrapf(govtypes.ErrInvalidSigner, "invalid authority; expected %s, got %s", s.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	sender, err := sdk.AccAddressFromBech32(msg.Authority)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"params": contractParams{
		msg.Params.SignedBlocksWindow, msg.Params.MinSignedPerWindow,
		int64(msg.Params.DowntimeJailDuration),
		msg.Params.SlashFractionDoubleSign, msg.Params.SlashFractionDowntime,
	}}
	if err := s.contract.execute(ctx, sender, "update_params", body); err != nil {
		return nil, err
	}
	return &slashingtypes.MsgUpdateParamsResponse{}, nil
}

func (s Server) Params(goCtx context.Context, req *slashingtypes.QueryParamsRequest) (*slashingtypes.QueryParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.queries.Params(goCtx, req)
	}
	// The native server routes back here once the contract is active.
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	var p contractParams
	if err := s.contract.query(ctx, "params", struct{}{}, &p); err != nil {
		return nil, err
	}
	return &slashingtypes.QueryParamsResponse{Params: slashingtypes.NewParams(
		p.SignedBlocksWindow, p.MinSignedPerWindow, time.Duration(p.DowntimeJailDurationNs),
		p.SlashFractionDoubleSign, p.SlashFractionDowntime,
	)}, nil
}

func (s Server) SigningInfo(goCtx context.Context, req *slashingtypes.QuerySigningInfoRequest) (*slashingtypes.QuerySigningInfoResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.queries.SigningInfo(goCtx, req)
	}
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	if req.ConsAddress == "" {
		return nil, status.Errorf(codes.InvalidArgument, "invalid request")
	}
	if _, err := sdk.ConsAddressFromBech32(req.ConsAddress); err != nil {
		return nil, err
	}
	var info signingInfo
	err := s.contract.query(ctx, "signing_info", map[string]string{"address": req.ConsAddress}, &info)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "SigningInfo not found for validator %s", req.ConsAddress)
	}
	return &slashingtypes.QuerySigningInfoResponse{ValSigningInfo: info.native()}, nil
}

func (s Server) SigningInfos(goCtx context.Context, req *slashingtypes.QuerySigningInfosRequest) (*slashingtypes.QuerySigningInfosResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.queries.SigningInfos(goCtx, req)
	}
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	records, err := s.contract.signingInfos(ctx)
	if err != nil {
		return nil, err
	}
	infos, page, err := paginate(records, req.Pagination, func(info signingInfo) ([]byte, error) {
		cons, err := sdk.ConsAddressFromBech32(info.Address)
		return address.MustLengthPrefix(cons), err
	}, func(info signingInfo) (slashingtypes.ValidatorSigningInfo, error) {
		return info.native(), nil
	})
	if err != nil {
		return nil, err
	}
	return &slashingtypes.QuerySigningInfosResponse{Info: infos, Pagination: page}, nil
}

// EvidenceServer does the same for the x/evidence queries.
type EvidenceServer struct {
	contract Contract
	queries  evidencetypes.QueryServer
}

func NewEvidenceServer(contract Contract, queries evidencetypes.QueryServer) EvidenceServer {
	return EvidenceServer{contract, queries}
}

type evidenceRecord struct {
	Hash     string       `json:"hash"`
	Evidence equivocation `json:"evidence"`
}

func (s EvidenceServer) Evidence(goCtx context.Context, req *evidencetypes.QueryEvidenceRequest) (*evidencetypes.QueryEvidenceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.queries.Evidence(goCtx, req)
	}
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	if req.Hash == "" {
		return nil, status.Errorf(codes.InvalidArgument, "invalid request; hash is empty")
	}
	if _, err := hex.DecodeString(req.Hash); err != nil {
		return nil, sdkioerrors.Wrap(err, "invalid evidence hash")
	}
	var found *equivocation
	if err := s.contract.query(ctx, "evidence", map[string]string{"hash": req.Hash}, &found); err != nil {
		return nil, err
	}
	if found == nil {
		return nil, status.Errorf(codes.NotFound, "evidence %s not found", req.Hash)
	}
	packed, err := codectypes.NewAnyWithValue(found.native())
	if err != nil {
		return nil, err
	}
	return &evidencetypes.QueryEvidenceResponse{Evidence: packed}, nil
}

func (s EvidenceServer) AllEvidence(goCtx context.Context, req *evidencetypes.QueryAllEvidenceRequest) (*evidencetypes.QueryAllEvidenceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if !s.contract.Active(ctx) {
		return s.queries.AllEvidence(goCtx, req)
	}
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	records, err := s.contract.allEvidence(ctx)
	if err != nil {
		return nil, err
	}
	items, page, err := paginate(records, req.Pagination, func(record evidenceRecord) ([]byte, error) {
		return hex.DecodeString(record.Hash)
	}, func(record evidenceRecord) (*codectypes.Any, error) {
		return codectypes.NewAnyWithValue(proto.Message(record.Evidence.native()))
	})
	if err != nil {
		return nil, err
	}
	return &evidencetypes.QueryAllEvidenceResponse{Evidence: items, Pagination: page}, nil
}

func (c Contract) signingInfos(ctx sdk.Context) ([]signingInfo, error) {
	return readAll(func(after any) (page []signingInfo, err error) {
		err = c.query(ctx, "signing_infos", map[string]any{"start_after": after, "limit": pageSize}, &page)
		return page, err
	}, func(info signingInfo) any { return info.Address })
}

func (c Contract) allEvidence(ctx sdk.Context) ([]evidenceRecord, error) {
	return readAll(func(after any) (page []evidenceRecord, err error) {
		err = c.query(ctx, "all_evidence", map[string]any{"start_after": after, "limit": pageSize}, &page)
		return page, err
	}, func(record evidenceRecord) any { return record.Hash })
}

// ExportGenesis returns the contract's state as native genesis. The contract
// must be active.
func (s Server) ExportGenesis(ctx sdk.Context) (*slashingtypes.GenesisState, error) {
	params, err := s.Params(sdk.WrapSDKContext(ctx), &slashingtypes.QueryParamsRequest{})
	if err != nil {
		return nil, err
	}
	records, err := s.contract.signingInfos(ctx)
	if err != nil {
		return nil, err
	}
	infos := []slashingtypes.SigningInfo{}
	missed := []slashingtypes.ValidatorMissedBlocks{}
	for _, record := range records {
		var slots []sdkmath.Int
		err := s.contract.query(ctx, "missed_slots", map[string]string{"address": record.Address}, &slots)
		if err != nil {
			return nil, err
		}
		blocks := []slashingtypes.MissedBlock{}
		for _, slot := range slots {
			blocks = append(blocks, slashingtypes.NewMissedBlock(slot.Int64(), true))
		}
		infos = append(infos, slashingtypes.SigningInfo{Address: record.Address, ValidatorSigningInfo: record.native()})
		missed = append(missed, slashingtypes.ValidatorMissedBlocks{Address: record.Address, MissedBlocks: blocks})
	}
	return slashingtypes.NewGenesisState(params.Params, infos, missed), nil
}

// ExportGenesis returns the contract's evidence as native genesis.
func (s EvidenceServer) ExportGenesis(ctx sdk.Context) (*evidencetypes.GenesisState, error) {
	records, err := s.contract.allEvidence(ctx)
	if err != nil {
		return nil, err
	}
	packed := make([]*codectypes.Any, len(records))
	for i, record := range records {
		if packed[i], err = codectypes.NewAnyWithValue(record.Evidence.native()); err != nil {
			return nil, err
		}
	}
	return &evidencetypes.GenesisState{Evidence: packed}, nil
}

// readAll follows the contract's pages. start_after is null on the first one.
func readAll[T any](read func(after any) ([]T, error), cursor func(T) any) ([]T, error) {
	var all []T
	var after any
	for {
		page, err := read(after)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			return all, nil
		}
		after = cursor(page[len(page)-1])
	}
}

// paginate applies the SDK's own paging rules to the native store keys, so
// clients see the same pages and next keys as before.
func paginate[T, R any](
	records []T, req *query.PageRequest,
	key func(T) ([]byte, error), convert func(T) (R, error),
) (out []R, page *query.PageResponse, err error) {
	store := dbadapter.Store{DB: dbm.NewMemDB()}
	byKey := make(map[string]T, len(records))
	for _, record := range records {
		k, err := key(record)
		if err != nil {
			return nil, nil, err
		}
		store.Set(k, []byte{1})
		byKey[string(k)] = record
	}
	page, err = query.Paginate(store, req, func(k, _ []byte) error {
		converted, err := convert(byKey[string(k)])
		out = append(out, converted)
		return err
	})
	return out, page, err
}
