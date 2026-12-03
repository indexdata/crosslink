ALTER TABLE symbols DROP COLUMN id;
ALTER TABLE symbols DROP CONSTRAINT symbols_authority_symbol_key;
ALTER TABLE symbols ADD PRIMARY KEY (authority, symbol);
