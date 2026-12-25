package engine

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// positionError reports a position command that was refused or cut short. It
// does not wait for debug mode: the next go answers for another position than
// the GUI believes, and this line is the only sign of it.
func (uci *UCIEngine) positionError(output io.Writer, format string, args ...any) {
	uci.sendUCIMessage(output, "info string error position: "+fmt.Sprintf(format, args...))
}

// moveCounter clamps a FEN halfmove clock or move number to what the position
// can hold. The halfmove limit leaves a uint8 room to keep counting past the
// fifty-move rule. "-" is the default; other non-numbers are left for ParseFEN.
func moveCounter(field, missing string, limit int64) string {
	if field == "-" {
		return missing
	}
	n, err := strconv.ParseInt(field, 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return field
	}
	return strconv.FormatInt(min(max(n, 0), limit), 10)
}

// keepOptionValue returns a setoption command's arguments with everything after
// "value" as one argument, so that spaces inside a path survive.
func keepOptionValue(command string, args []string) []string {
	i := slices.Index(args, "value")
	if i < 0 || i+1 == len(args) {
		return args
	}
	rest := strings.TrimPrefix(command, "setoption")
	for _, field := range args[:i+1] {
		rest = strings.TrimPrefix(strings.TrimLeftFunc(rest, unicode.IsSpace), field)
	}
	return append(slices.Clip(args[:i+1]), strings.TrimSpace(rest))
}

// playableFEN parses a FEN that a GUI asks the engine to play from. It refuses
// boards that move generation and the network cannot handle, and drops castling
// and en passant rights that the board does not support. ParseFEN stays
// permissive for tools and tests.
func playableFEN(fields []string) (*Position, error) {
	pos, err := ParseFEN(strings.Join(fields, " "))
	if err != nil {
		return nil, err
	}
	for _, side := range []struct {
		name         string
		king, pawn   Piece
		ownOccupancy uint64
	}{
		{"white", WhiteKing, WhitePawn, pos.Board.WhiteOccupancy()},
		{"black", BlackKing, BlackPawn, pos.Board.BlackOccupancy()},
	} {
		if n := PopCount(pos.Board.PieceOccupancy(side.king)); n != 1 {
			return nil, fmt.Errorf("%s has %d kings", side.name, n)
		}
		if n := PopCount(side.ownOccupancy); n > 16 {
			return nil, fmt.Errorf("%s has %d pieces", side.name, n)
		}
		const endRanks = 0xff000000000000ff
		if pos.Board.PieceOccupancy(side.pawn)&endRanks != 0 {
			return nil, fmt.Errorf("%s has a pawn on the first or last rank", side.name)
		}
	}
	if isInCheck(pos, pos.Side.Other()) {
		return nil, errors.New("the side not to move is in check")
	}

	at := func(square Square, piece Piece) bool { return pos.Board.PieceAt(square) == piece }
	rights := ""
	for _, right := range fields[2] {
		switch {
		case right == 'K' && at(E1, WhiteKing) && at(H1, WhiteRook),
			right == 'Q' && at(E1, WhiteKing) && at(A1, WhiteRook),
			right == 'k' && at(E8, BlackKing) && at(H8, BlackRook),
			right == 'q' && at(E8, BlackKing) && at(A8, BlackRook):
			rights += string(right)
		}
	}
	if rights == "" {
		rights = "-"
	}
	// The en passant square and the one the pawn left are empty, and the pawn
	// stands just past them.
	enPassant := "-"
	if target, err := ParseSquare(fields[3]); err == nil {
		rank, pawn, forward := Rank6, BlackPawn, Square(8)
		if pos.Side == Black {
			rank, pawn, forward = Rank3, WhitePawn, -8
		}
		if target.Rank() == rank && at(target, NoPiece) && at(target+forward, NoPiece) && at(target-forward, pawn) {
			enPassant = fields[3]
		}
	}
	if rights == fields[2] && enPassant == fields[3] {
		return pos, nil
	}
	fields = append([]string(nil), fields...)
	fields[2], fields[3] = rights, enPassant
	return ParseFEN(strings.Join(fields, " "))
}
