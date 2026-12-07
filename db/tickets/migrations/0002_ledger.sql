-- Ledger kit schema (P1-05; TD §3.1, §3.2; INV M1–M4, M6). Runs as the owner.
-- db/pay and db/tickets hold the same file except the application role;
-- internal/kit/ledger TestMigrations_LedgerIdentical keeps them so.

CREATE SCHEMA ledger;

CREATE TABLE ledger.accounts (
  id uuid PRIMARY KEY, code text NOT NULL, owner_id uuid, shard smallint NOT NULL DEFAULT 0,
  currency char(3) NOT NULL, normal_side text NOT NULL CHECK (normal_side IN ('debit','credit')),
  posted bigint NOT NULL DEFAULT 0,
  pending_dr bigint NOT NULL DEFAULT 0 CHECK (pending_dr >= 0),
  pending_cr bigint NOT NULL DEFAULT 0 CHECK (pending_cr >= 0),
  lower_bound bigint,                                                    -- on the available balance
  CONSTRAINT accounts_code_owner_shard_currency_key UNIQUE NULLS NOT DISTINCT (code, owner_id, shard, currency),
  CONSTRAINT within_bound CHECK (lower_bound IS NULL OR
    (CASE normal_side WHEN 'credit' THEN -posted - pending_dr ELSE posted - pending_cr END) >= lower_bound),  -- M4
  CONSTRAINT bounded_accounts_unsharded CHECK (lower_bound IS NULL OR shard = 0)
);

CREATE TABLE ledger.entries (
  id uuid PRIMARY KEY, kind text NOT NULL, phase text NOT NULL CHECK (phase IN ('pending','posted')),
  currency char(3) NOT NULL, reference_type text NOT NULL, reference_id uuid NOT NULL,
  pending_expires_at timestamptz,
  xact_id xid8 NOT NULL DEFAULT pg_current_xact_id(),
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT entries_kind_reference_id_key UNIQUE (kind, reference_id),  -- M6
  CONSTRAINT entries_pending_expiry CHECK ((phase = 'pending') = (pending_expires_at IS NOT NULL))
);

CREATE TABLE ledger.postings (
  entry_id uuid NOT NULL REFERENCES ledger.entries(id), seq smallint NOT NULL,
  account_id uuid NOT NULL REFERENCES ledger.accounts(id),
  amount bigint NOT NULL CHECK (amount <> 0),                            -- + debit, − credit
  PRIMARY KEY (entry_id, seq)
);

CREATE TABLE ledger.pending_resolutions (
  pending_entry_id uuid PRIMARY KEY REFERENCES ledger.entries(id),
  outcome text NOT NULL CHECK (outcome IN ('POSTED','VOIDED','EXPIRED')),
  posted_amount bigint NOT NULL DEFAULT 0 CHECK (posted_amount >= 0),
  resolving_entry_id uuid REFERENCES ledger.entries(id),
  resolved_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT resolutions_posted_has_entry CHECK ((outcome = 'POSTED') = (resolving_entry_id IS NOT NULL))
);

CREATE TABLE ledger.unsealed (entry_id uuid PRIMARY KEY);

CREATE TABLE ledger.seals (seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  entry_id uuid NOT NULL UNIQUE REFERENCES ledger.entries(id),
  entry_hash bytea NOT NULL, chain_hash bytea NOT NULL, sealed_at timestamptz NOT NULL DEFAULT now());

-- postings_apply (TD §3.1): applies a posting to the cached balances (M2).
-- Guards: the posting is written in its entry's transaction, and its account
-- has the entry's currency (M1 per currency). within_bound fires on the UPDATE.
CREATE FUNCTION ledger.postings_apply() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; e_currency char(3); e_xact xid8; a_currency char(3);
BEGIN
  SELECT phase, currency, xact_id INTO e_phase, e_currency, e_xact
    FROM ledger.entries WHERE id = NEW.entry_id;
  IF e_xact <> pg_current_xact_id() THEN
    RAISE EXCEPTION 'ledger: posting % of entry % is not written in the entry''s transaction', NEW.seq, NEW.entry_id
      USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_same_transaction';
  END IF;
  SELECT currency INTO a_currency FROM ledger.accounts WHERE id = NEW.account_id;
  IF a_currency <> e_currency THEN
    RAISE EXCEPTION 'ledger: account % has currency %, entry % has %', NEW.account_id, a_currency, NEW.entry_id, e_currency
      USING ERRCODE = 'check_violation', CONSTRAINT = 'posting_currency';
  END IF;
  IF e_phase = 'posted' THEN
    UPDATE ledger.accounts SET posted = posted + NEW.amount WHERE id = NEW.account_id;
  ELSIF NEW.amount > 0 THEN
    UPDATE ledger.accounts SET pending_dr = pending_dr + NEW.amount WHERE id = NEW.account_id;
  ELSE
    UPDATE ledger.accounts SET pending_cr = pending_cr - NEW.amount WHERE id = NEW.account_id;
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER postings_apply AFTER INSERT ON ledger.postings
  FOR EACH ROW EXECUTE FUNCTION ledger.postings_apply();

-- resolutions_apply (TD §3.1, §3.2): releases the pending amounts of a resolved
-- hold. Guards: the target is a pending entry with both its postings; POSTED
-- moves at most the held amount; VOIDED and EXPIRED move nothing.
CREATE FUNCTION ledger.resolutions_apply() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; n bigint; held bigint;
BEGIN
  SELECT phase INTO e_phase FROM ledger.entries WHERE id = NEW.pending_entry_id;
  IF e_phase <> 'pending' THEN
    RAISE EXCEPTION 'ledger: entry % is not pending', NEW.pending_entry_id
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_of_pending';
  END IF;
  SELECT count(*), max(amount) INTO n, held FROM ledger.postings WHERE entry_id = NEW.pending_entry_id;
  IF n <> 2 THEN
    RAISE EXCEPTION 'ledger: hold % has % postings; a hold is resolved after both are written', NEW.pending_entry_id, n
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_of_complete_hold';
  END IF;
  IF NEW.posted_amount > held OR (NEW.outcome <> 'POSTED' AND NEW.posted_amount <> 0) THEN
    RAISE EXCEPTION 'ledger: resolution % of entry % moves %, held %', NEW.outcome, NEW.pending_entry_id, NEW.posted_amount, held
      USING ERRCODE = 'check_violation', CONSTRAINT = 'resolution_amount';
  END IF;
  UPDATE ledger.accounts a SET
      pending_dr = a.pending_dr - CASE WHEN p.amount > 0 THEN p.amount ELSE 0 END,
      pending_cr = a.pending_cr - CASE WHEN p.amount < 0 THEN -p.amount ELSE 0 END
    FROM ledger.postings p
   WHERE p.entry_id = NEW.pending_entry_id AND a.id = p.account_id;
  RETURN NULL;
END $$;
CREATE TRIGGER resolutions_apply AFTER INSERT ON ledger.pending_resolutions
  FOR EACH ROW EXECUTE FUNCTION ledger.resolutions_apply();

-- entry_balanced, posting_balanced (TD §3.1, INV M1): at commit, an entry has
-- at least 2 postings, exactly 2 if pending, and sums to 0.
CREATE FUNCTION ledger.assert_entry_balanced(entry uuid, rule text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  e_phase text; n bigint; total numeric;
BEGIN
  SELECT phase INTO e_phase FROM ledger.entries WHERE id = entry;
  SELECT count(*), coalesce(sum(amount), 0) INTO n, total FROM ledger.postings WHERE entry_id = entry;
  IF n < 2 OR total <> 0 OR (e_phase = 'pending' AND n <> 2) THEN
    RAISE EXCEPTION 'ledger: entry % (%) is unbalanced: % postings, sum %', entry, e_phase, n, total
      USING ERRCODE = 'check_violation', CONSTRAINT = rule;
  END IF;
END $$;

CREATE FUNCTION ledger.entry_balanced() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  PERFORM ledger.assert_entry_balanced(NEW.id, 'entry_balanced');
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entry_balanced AFTER INSERT ON ledger.entries
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.entry_balanced();

CREATE FUNCTION ledger.posting_balanced() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  PERFORM ledger.assert_entry_balanced(NEW.entry_id, 'posting_balanced');
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER posting_balanced AFTER INSERT ON ledger.postings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.posting_balanced();

-- reject_mutation (TD §3.1, INV M3): entries, postings, resolutions and seals
-- are append-only for every role, the owner included; TRUNCATE too.
CREATE FUNCTION ledger.reject_mutation() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
BEGIN
  RAISE EXCEPTION 'ledger: % on ledger.% is rejected: the ledger is append-only (INV M3)', TG_OP, TG_TABLE_NAME
    USING ERRCODE = 'restrict_violation';
END $$;
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.entries
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.postings
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.pending_resolutions
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_mutation BEFORE UPDATE OR DELETE ON ledger.seals
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.entries
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.postings
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.pending_resolutions
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON ledger.seals
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();

-- lock_accounts (TD §3.3, §18.1 level 6, §28.1 level 12): locks the given
-- accounts once, in id order, and returns their balances. FOR UPDATE needs the
-- UPDATE privilege, which the application role must not have (M2), so the lock
-- is taken by this owner function; row locks belong to the caller's transaction.
CREATE FUNCTION ledger.lock_accounts(ids uuid[]) RETURNS SETOF ledger.accounts
LANGUAGE sql SECURITY DEFINER SET search_path = '' AS $$
  SELECT * FROM ledger.accounts WHERE id = ANY (ids) ORDER BY id FOR UPDATE
$$;

-- Application role (TD §8.3): SELECT and INSERT, no UPDATE, DELETE or
-- TRUNCATE on any ledger table (INV M3 Detect). INSERT is column-level where a
-- column is a balance (M2), the database clock (TD §1.3) or the transaction id.
GRANT USAGE ON SCHEMA ledger TO tickets_app;
GRANT SELECT ON ledger.accounts, ledger.entries, ledger.postings,
  ledger.pending_resolutions, ledger.unsealed, ledger.seals TO tickets_app;
GRANT INSERT (id, code, owner_id, shard, currency, normal_side, lower_bound) ON ledger.accounts TO tickets_app;
GRANT INSERT (id, kind, phase, currency, reference_type, reference_id, pending_expires_at) ON ledger.entries TO tickets_app;
GRANT INSERT ON ledger.postings, ledger.unsealed TO tickets_app;
GRANT INSERT (pending_entry_id, outcome, posted_amount, resolving_entry_id) ON ledger.pending_resolutions TO tickets_app;
GRANT INSERT (entry_id, entry_hash, chain_hash) ON ledger.seals TO tickets_app;
GRANT EXECUTE ON FUNCTION ledger.lock_accounts(uuid[]) TO tickets_app;
