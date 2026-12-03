-- Every symbol gets a new row id. The ids from before version 029 are gone.
ALTER TABLE symbols DROP CONSTRAINT symbols_pkey;
ALTER TABLE symbols ADD COLUMN id uuid DEFAULT gen_random_uuid() PRIMARY KEY;
ALTER TABLE symbols ADD CONSTRAINT symbols_authority_symbol_key UNIQUE (authority, symbol);
