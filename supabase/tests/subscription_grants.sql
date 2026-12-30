-- Run with psql -v ON_ERROR_STOP=1 against a migrated disposable database.
BEGIN;
SET LOCAL ROLE conduit_relay_service;
DO $$
DECLARE
    a text := replace(gen_random_uuid()::text, '-', '') || repeat('a',32);
    b text := replace(gen_random_uuid()::text, '-', '') || repeat('b',32);
    ref text := 'sub_' || a;
BEGIN
    PERFORM private.replace_grant(a,'label','turnkey_account',ref,NULL,now(),now()+interval '1 year',
        690,2,100,true,ARRAY['wot:personal'],1);
    PERFORM private.replace_grant(b,'label','turnkey_account',ref,NULL,now(),now()+interval '1 year',
        21,0,0,false,ARRAY['wot:personal'],1);
    IF (SELECT count(*) FROM private.active_grants WHERE external_subscription_id=ref) <> 2 THEN
        RAISE EXCEPTION 'independent keys cannot share a reference';
    END IF;
    BEGIN
        INSERT INTO public.subscriber_entitlements(pubkey,tier,active_listing_cap,expires_at)
        VALUES (a,'duplicate',0,now());
        RAISE EXCEPTION 'duplicate grant accepted';
    EXCEPTION WHEN unique_violation THEN NULL;
    END;
    BEGIN
        UPDATE public.subscriber_entitlements SET external_subscription_id=' ' WHERE pubkey=a;
        RAISE EXCEPTION 'empty reference accepted';
    EXCEPTION WHEN check_violation THEN NULL;
    END;
    PERFORM private.replace_grant(a,'other','l402',NULL,NULL,now(),now()+interval '1 day',
        0,0,0,false,'{}',1);
    IF NOT EXISTS (SELECT FROM private.active_grants WHERE pubkey=a AND external_subscription_id IS NULL
        AND active_listing_cap=0 AND open_market_cap=0 AND merchants_per_market_cap=0
        AND NOT commercial_hosting_allowed AND entitled_capabilities='{}' AND expires_at=now()+interval '1 day')
    THEN RAISE EXCEPTION 'permissions or validity leaked across replacement'; END IF;
    UPDATE public.subscriber_entitlements SET starts_at=now()+interval '1 hour' WHERE pubkey=a;
    IF EXISTS (SELECT FROM private.active_grants WHERE pubkey=a) THEN RAISE EXCEPTION 'future grant'; END IF;
    UPDATE public.subscriber_entitlements SET starts_at=now()-interval '1 day',expires_at=now() WHERE pubkey=a;
    IF EXISTS (SELECT FROM private.active_grants WHERE pubkey=a) OR
       NOT EXISTS (SELECT FROM private.active_grants WHERE pubkey=b) THEN RAISE EXCEPTION 'expiry isolation'; END IF;
    UPDATE public.subscriber_entitlements SET status='revoked' WHERE pubkey=b;
    IF EXISTS (SELECT FROM private.active_grants WHERE pubkey=b) THEN RAISE EXCEPTION 'revoked grant'; END IF;
END $$;
ROLLBACK;
