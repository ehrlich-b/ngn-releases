"""Sum binary features from either a dense mask or packed embedding bags."""

from typing import NamedTuple

import torch
from torch.nn.functional import embedding_bag


class SparseFeatures(NamedTuple):
    indices: torch.Tensor
    offsets: torch.Tensor


def sum_features(features, weights):
    if isinstance(features, SparseFeatures):
        return embedding_bag(features.indices, weights, features.offsets,
                             mode="sum", include_last_offset=True)
    return features.to(weights.dtype) @ weights
