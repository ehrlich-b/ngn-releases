"""Scalar PP_3Wide encoder for integer evaluation."""

from itertools import combinations


PP3WIDE_ROWS = 1488

# Pairs are ordered lexicographically by canonical square, with a1 = 0.
_PAIRS = {pair: index for index, pair in enumerate(
    (a, b) for a, b in combinations(range(8, 56), 2) if abs(a % 8 - b % 8) <= 1
)}


def pp3wide_indices(position, perspective):
    """Return active rows for one perspective, independently of torch decoding."""
    king = next(int(sq) for sq, piece in zip(position.squares, position.pieces)
                if piece == 5 + 6 * perspective)
    transform = (56 if perspective else 0) ^ (7 if king % 8 >= 4 else 0)
    pawns = sorted((int(sq) ^ transform, piece // 6 == perspective)
                   for sq, piece in zip(position.squares, position.pieces)
                   if piece in (0, 6) and 8 <= sq < 56)
    rows = []
    for (a, own_a), (b, own_b) in combinations(pawns, 2):
        if abs(a % 8 - b % 8) <= 1:
            color = (0 if own_a else 1) if own_a == own_b else (2 if own_a else 3)
            rows.append(4 * _PAIRS[a, b] + color)
    return rows
