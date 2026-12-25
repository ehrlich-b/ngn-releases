"""NGP2 T50416 wire keys and scalar occupied-contact reference."""

from functools import lru_cache
from hashlib import sha256
from operator import index


T50416_VERSION = 4
T50416_ROWS = 50416
T50416_Q = 254
T50416_LIMIT = 126
KB16_SHA256 = "86c900cfb89064fb2ab00b4d893ec7938d339f9121b07b383befa263f66394ac"
T50416_SHA256 = "b3761c409f9409bc745184cd1f57dd9b44f90a603bd3453267fa7a150b82253f"
T50416_MARKER = bytes([T50416_VERSION]) + bytes.fromhex(T50416_SHA256)


def require_kb16(mapping):
    if mapping is None or sha256(bytes(map(index, mapping))).hexdigest() != KB16_SHA256:
        raise ValueError("T50416 requires the frozen KB16 map")


_TYPES = "PNBRQK"
_VICTIMS = ("NR", "PNBRQ", "PNBR", "PNBR", "PNBRQ")
_DIAGONAL = ((1, 1), (-1, 1), (-1, -1), (1, -1))
_STRAIGHT = ((0, 1), (1, 0), (0, -1), (-1, 0))
_KNIGHT = ((1, 2), (2, 1), (-1, 2), (-2, 1), (1, -2), (2, -1), (-1, -2), (-2, -1))


def _keys():
    for color in (0, 1):
        for kind, targets in enumerate(_VICTIMS):
            for other in (0, 1):
                for name in targets:
                    victim = _TYPES.index(name)
                    for source in range(64):
                        if kind == 0 and not 8 <= source < 56:
                            continue
                        for target in range(64):
                            if target == source or (kind == victim and target > source):
                                continue
                            if victim == 0 and not 8 <= target < 56:
                                continue
                            dr = target // 8 - source // 8
                            x, y = abs(target % 8 - source % 8), abs(dr)
                            if (x == 1 and dr == 1 - 2 * color, x * y == 2, x == y,
                                    x * y == 0, x == y or x * y == 0)[kind]:
                                yield bytes((color, kind, other, victim, source, target))


@lru_cache(maxsize=1)
def t50416_keys():
    """Immutable six-byte keys in row order. Both type bytes use PNBRQK codes."""
    keys = tuple(_keys())
    if len(keys) != T50416_ROWS or sha256(b"".join(keys)).hexdigest() != T50416_SHA256:
        raise ValueError("T50416 row contract mismatch")
    return keys


@lru_cache(maxsize=1)
def _layout():
    return {key: row for row, key in enumerate(t50416_keys())}


def _contacts(board, source, piece):
    kind = piece % 6
    if kind == 5:
        return
    if kind == 0:
        if not 8 <= source < 56:
            return
        step = 1 if piece == 0 else -1
        directions = ((1, step), (-1, step))
    else:
        directions = (_KNIGHT, _DIAGONAL, _STRAIGHT, _DIAGONAL + _STRAIGHT)[kind - 1]
    for df, dr in directions:
        file, rank = source % 8 + df, source // 8 + dr
        while 0 <= file < 8 and 0 <= rank < 8:
            target = rank * 8 + file
            if target in board:
                yield target
                break
            if kind < 2:
                break
            file += df
            rank += dr


def t50416_indices(position, perspective):
    """One view in raw source, raw target order. Every occupant stops a ray."""
    try:
        squares = tuple(map(index, position.squares))
        pieces = tuple(map(index, position.pieces))
        stm, perspective = index(position.stm), index(perspective)
    except TypeError as exc:
        raise ValueError("Expected integer squares, pieces and sides") from exc
    if (perspective not in (0, 1) or stm not in (0, 1) or len(squares) != len(pieces)
            or not 2 <= len(squares) <= 32 or len(set(squares)) != len(squares)
            or any(not 0 <= s < 64 for s in squares) or any(not 0 <= p < 12 for p in pieces)
            or pieces.count(5) != 1 or pieces.count(11) != 1):
        raise ValueError("Invalid T50416 position or perspective")
    board = dict(zip(squares, pieces))
    king = squares[pieces.index(5 + 6 * perspective)]
    flip = (56 * perspective) ^ (7 if king % 8 >= 4 else 0)
    layout = _layout()
    rows = []
    for source in sorted(board):
        piece = board[source]
        for target in sorted(_contacts(board, source, piece)):
            victim = board[target]
            key = bytes((piece // 6 ^ perspective, piece % 6, victim // 6 ^ perspective,
                         victim % 6, source ^ flip, target ^ flip))
            row = layout.get(key)
            if row is not None:
                rows.append(row)
    return rows


def t50416_bags(positions):
    """Flatten White bags then Black bags, including a final offset."""
    positions = tuple(positions)
    indices, offsets = [], [0]
    for side in (0, 1):
        for position in positions:
            indices.extend(t50416_indices(position, side))
            offsets.append(len(indices))
    return indices, offsets
