-- The board's cards in the order it shows them, so its render sorts nothing.
DROP INDEX cards_board;
CREATE INDEX cards_board ON cards(board_id, list_id, position) WHERE archived_at IS NULL;
