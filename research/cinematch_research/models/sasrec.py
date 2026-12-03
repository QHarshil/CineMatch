"""SASRec with a full-softmax cross-entropy loss, on item IDs only.

The network is self-attentive sequential recommendation (Kang and McAuley,
ICDM 2018). The loss follows Klenitskiy and Vasilev (RecSys 2023): every
position predicts the next title with a softmax over the whole catalog
instead of one sampled negative, which they found closes most of the gap to
BERT4Rec. Item embeddings double as the output layer.

Sequences are a user's positives in time order. Token 0 is padding, so the
title at universe index ``i`` is token ``i + 1``. Inputs are left-padded, so
the newest title always sits in the last position.
"""

import copy
import math
import time
from collections.abc import Callable
from dataclasses import dataclass, field

import numpy as np
import torch
from torch import nn
from torch.nn import functional as F

from cinematch_research.data.split import RaggedItems

PADDING_TOKEN = 0
NO_TARGET = -1


@dataclass(frozen=True)
class SasrecSettings:
    """Architecture and optimiser settings for one SASRec fit."""

    dim: int
    blocks: int
    heads: int
    max_length: int
    dropout: float
    learning_rate: float
    batch_size: int
    weight_decay: float = 0.0

    def describe(self) -> dict:
        """Return the settings as JSON-friendly values."""
        return {
            "dim": self.dim,
            "blocks": self.blocks,
            "heads": self.heads,
            "max_length": self.max_length,
            "dropout": self.dropout,
            "learning_rate": self.learning_rate,
            "batch_size": self.batch_size,
            "weight_decay": self.weight_decay,
        }


@dataclass(frozen=True)
class TrainingWindows:
    """Next-title training examples cut from time-ordered sequences.

    ``inputs`` holds left-padded tokens and ``targets`` the universe index of
    the title that follows each input position, or ``NO_TARGET`` under
    padding. ``sources`` is the sequence row each window came from.
    """

    inputs: np.ndarray
    targets: np.ndarray
    sources: np.ndarray

    def __len__(self) -> int:
        return self.inputs.shape[0]


def training_windows(sequences: RaggedItems, max_length: int) -> TrainingWindows:
    """Cut every sequence into windows that predict each title after the first.

    Windows are taken from the newest end, ``max_length`` targets at a time,
    so every title except a sequence's first is a target exactly once and
    sees up to ``max_length`` earlier titles as context. The oldest window of
    a sequence is the short, padded one.
    """
    lengths = sequences.lengths()
    per_sequence = np.where(lengths >= 2, -(-(lengths - 1) // max_length), 0)
    sources = np.repeat(np.arange(lengths.size), per_sequence)
    run_start = np.cumsum(per_sequence) - per_sequence
    window_rank = np.arange(sources.size) - np.repeat(run_start, per_sequence)
    starts_of_sequence = sequences.offsets[:-1][sources]
    ends = sequences.offsets[1:][sources] - window_rank * max_length
    starts = np.maximum(starts_of_sequence, ends - max_length - 1)

    # Column c of a window reads the input at ends - 1 - max_length + c.
    positions = ends[:, None] - 1 - max_length + np.arange(max_length)[None, :]
    present = positions >= starts[:, None]
    safe = np.where(present, positions, 0)
    items = sequences.items
    inputs = np.where(present, items[safe] + 1, PADDING_TOKEN).astype(np.int32)
    targets = np.where(present, items[np.where(present, safe + 1, 0)], NO_TARGET)
    return TrainingWindows(
        inputs=inputs,
        targets=targets.astype(np.int32),
        sources=sources.astype(np.int32),
    )


def left_padded_tokens(histories: RaggedItems, max_length: int) -> np.ndarray:
    """The newest ``max_length`` titles of each list as left-padded tokens."""
    ends = histories.offsets[1:]
    positions = ends[:, None] - max_length + np.arange(max_length)[None, :]
    present = positions >= histories.offsets[:-1][:, None]
    tokens = np.zeros(positions.shape, dtype=np.int64)
    tokens[present] = histories.items[positions[present]].astype(np.int64) + 1
    return tokens


class SelfAttentionBlock(nn.Module):
    """Pre-norm causal self-attention followed by a position-wise layer."""

    def __init__(self, dim: int, heads: int, dropout: float):
        super().__init__()
        if dim % heads:
            raise ValueError("dim must be a multiple of heads")
        self.heads = heads
        self.attention_dropout = dropout
        self.attention_norm = nn.LayerNorm(dim)
        self.query_key_value = nn.Linear(dim, 3 * dim)
        self.attention_output = nn.Linear(dim, dim)
        self.feed_forward_norm = nn.LayerNorm(dim)
        self.feed_forward = nn.Sequential(
            nn.Linear(dim, dim), nn.ReLU(), nn.Dropout(dropout), nn.Linear(dim, dim)
        )
        self.residual_dropout = nn.Dropout(dropout)

    def forward(self, hidden: torch.Tensor, allowed: torch.Tensor) -> torch.Tensor:
        """``allowed`` is a ``(batch, 1, length, length)`` attention mask."""
        batch, length, dim = hidden.shape
        projected = self.query_key_value(self.attention_norm(hidden))
        query, key, value = projected.view(
            batch, length, 3, self.heads, dim // self.heads
        ).permute(2, 0, 3, 1, 4)
        attended = F.scaled_dot_product_attention(
            query,
            key,
            value,
            attn_mask=allowed,
            dropout_p=self.attention_dropout if self.training else 0.0,
        )
        attended = attended.transpose(1, 2).reshape(batch, length, dim)
        hidden = hidden + self.residual_dropout(self.attention_output(attended))
        return hidden + self.residual_dropout(
            self.feed_forward(self.feed_forward_norm(hidden))
        )


class SasrecNetwork(nn.Module):
    """Item and position embeddings, causal attention blocks, tied output."""

    def __init__(self, n_items: int, settings: SasrecSettings):
        super().__init__()
        self.n_items = n_items
        self.max_length = settings.max_length
        self.embedding_scale = math.sqrt(settings.dim)
        self.item_embedding = nn.Embedding(
            n_items + 1, settings.dim, padding_idx=PADDING_TOKEN
        )
        self.position_embedding = nn.Embedding(settings.max_length, settings.dim)
        self.embedding_dropout = nn.Dropout(settings.dropout)
        self.blocks = nn.ModuleList(
            SelfAttentionBlock(settings.dim, settings.heads, settings.dropout)
            for _ in range(settings.blocks)
        )
        self.final_norm = nn.LayerNorm(settings.dim)
        for parameter in self.parameters():
            if parameter.dim() == 2:
                nn.init.xavier_normal_(parameter)
        with torch.no_grad():
            self.item_embedding.weight[PADDING_TOKEN].zero_()

    def encode(self, tokens: torch.Tensor) -> torch.Tensor:
        """Hidden state after each position of ``(batch, length)`` tokens."""
        length = tokens.shape[1]
        positions = torch.arange(length, device=tokens.device)
        real = tokens != PADDING_TOKEN
        hidden = self.item_embedding(tokens) * self.embedding_scale
        hidden = self.embedding_dropout(hidden + self.position_embedding(positions))
        hidden = hidden * real.unsqueeze(-1)
        # Each position sees itself and the real titles before it. Padding
        # positions see only themselves, so no attention row is empty.
        causal = torch.ones(length, length, dtype=torch.bool, device=tokens.device)
        causal = torch.tril(causal)
        diagonal = torch.eye(length, dtype=torch.bool, device=tokens.device)
        allowed = causal & (real[:, None, :] | diagonal)
        allowed = allowed.unsqueeze(1)
        for block in self.blocks:
            hidden = block(hidden, allowed) * real.unsqueeze(-1)
        return self.final_norm(hidden)

    def item_logits(self, hidden: torch.Tensor) -> torch.Tensor:
        """Scores for every title (padding excluded) from hidden states."""
        return hidden @ self.item_embedding.weight[1:].T


@dataclass
class SasrecModel:
    """A fitted network that scores the next title after each history."""

    network: SasrecNetwork
    device: torch.device
    reads_sequences: bool = field(default=True, init=False)

    def score(self, histories: RaggedItems) -> np.ndarray:
        """Return writable ``(users, items)`` float32 scores."""
        tokens = left_padded_tokens(histories, self.network.max_length)
        self.network.eval()
        with torch.no_grad():
            hidden = self.network.encode(torch.from_numpy(tokens).to(self.device))
            logits = self.network.item_logits(hidden[:, -1])
        return logits.float().cpu().numpy()


@dataclass(frozen=True)
class EpochRecord:
    """Training loss and validation score after one epoch."""

    epoch: int
    train_loss: float
    validation: float | None
    seconds: float


@dataclass
class FitResult:
    """The fitted model and what each epoch did."""

    model: SasrecModel
    epochs: list[EpochRecord]
    best_epoch: int


def pick_device(requested: str = "auto") -> torch.device:
    """MPS when available, else CPU, unless a device is named."""
    if requested != "auto":
        return torch.device(requested)
    return torch.device("mps" if torch.backends.mps.is_available() else "cpu")


def fit_sasrec(
    windows: TrainingWindows,
    n_items: int,
    settings: SasrecSettings,
    max_epochs: int,
    seed: int,
    device: torch.device,
    validate: Callable[[SasrecModel], float] | None = None,
    patience: int = 3,
    log: Callable[[str], None] | None = None,
) -> FitResult:
    """Train with Adam on full-softmax cross-entropy.

    With ``validate``, the score is checked after every epoch, training stops
    once it has not improved for ``patience`` epochs, and the best epoch's
    weights are returned. Without it, all ``max_epochs`` run.
    """
    if len(windows) == 0:
        raise ValueError("SASRec needs at least one training window")
    torch.manual_seed(seed)
    order_rng = np.random.default_rng(seed)
    network = SasrecNetwork(n_items, settings).to(device)
    model = SasrecModel(network, device)
    optimizer = torch.optim.Adam(
        network.parameters(),
        lr=settings.learning_rate,
        betas=(0.9, 0.98),
        weight_decay=settings.weight_decay,
    )
    # The windows are small next to the logits, so they live on the device
    # and batches are gathered there.
    inputs = torch.from_numpy(windows.inputs).to(device)
    targets = torch.from_numpy(windows.targets).to(device)
    epochs: list[EpochRecord] = []
    best_score = -math.inf
    best_epoch = 0
    best_state = None
    for epoch in range(1, max_epochs + 1):
        started = time.perf_counter()
        network.train()
        order = torch.from_numpy(order_rng.permutation(len(windows))).to(device)
        total_loss = torch.zeros((), device=device)
        total_targets = torch.zeros((), device=device)
        for start in range(0, len(windows), settings.batch_size):
            batch = order[start : start + settings.batch_size]
            tokens = inputs[batch].long()
            labels = targets[batch].long()
            present = labels != NO_TARGET
            hidden = network.encode(tokens)[present]
            loss = F.cross_entropy(network.item_logits(hidden), labels[present])
            optimizer.zero_grad(set_to_none=True)
            loss.backward()
            optimizer.step()
            count = present.sum()
            total_loss += loss.detach() * count
            total_targets += count
        train_loss = float(total_loss / total_targets.clamp(min=1))
        score = validate(model) if validate is not None else None
        record = EpochRecord(
            epoch, train_loss, score, round(time.perf_counter() - started, 1)
        )
        epochs.append(record)
        if log is not None:
            log(
                f"epoch {epoch}: loss {train_loss:.4f}"
                + (f", validation {score:.5f}" if score is not None else "")
                + f" ({record.seconds}s)"
            )
        if validate is None:
            best_epoch = epoch
            continue
        if score > best_score:
            best_score, best_epoch = score, epoch
            best_state = copy.deepcopy(network.state_dict())
        elif epoch - best_epoch >= patience:
            break
    if best_state is not None:
        network.load_state_dict(best_state)
    return FitResult(model=model, epochs=epochs, best_epoch=best_epoch)
