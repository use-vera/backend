-- +goose Up

-- What place a name means, so "FCT (Abuja)", "Abuja" and "Federal Capital
-- Territory" are one, and picking Rivers finds what's on in Port Harcourt.
-- People pick a state; events are saved with a state or a city, as whoever
-- made them wrote it. A place that isn't listed is just its own name.
CREATE FUNCTION place_key(place text) RETURNS text LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT CASE name
        WHEN 'fct' THEN 'abuja' WHEN 'fct (abuja)' THEN 'abuja' WHEN 'fct abuja' THEN 'abuja' WHEN 'abuja fct' THEN 'abuja'
        WHEN 'federal capital territory' THEN 'abuja' WHEN 'abuja federal capital territory' THEN 'abuja'
        WHEN 'garki' THEN 'abuja' WHEN 'wuse' THEN 'abuja' WHEN 'maitama' THEN 'abuja' WHEN 'gwarinpa' THEN 'abuja' WHEN 'kubwa' THEN 'abuja'
        WHEN 'ikeja' THEN 'lagos' WHEN 'lekki' THEN 'lagos' WHEN 'victoria island' THEN 'lagos' WHEN 'ikoyi' THEN 'lagos' WHEN 'yaba' THEN 'lagos'
        WHEN 'surulere' THEN 'lagos' WHEN 'ajah' THEN 'lagos' WHEN 'ikorodu' THEN 'lagos' WHEN 'epe' THEN 'lagos' WHEN 'badagry' THEN 'lagos'
        WHEN 'port harcourt' THEN 'rivers' WHEN 'port-harcourt' THEN 'rivers' WHEN 'bonny' THEN 'rivers'
        WHEN 'ibadan' THEN 'oyo' WHEN 'ogbomoso' THEN 'oyo'
        WHEN 'abeokuta' THEN 'ogun' WHEN 'ijebu ode' THEN 'ogun' WHEN 'ijebu-ode' THEN 'ogun' WHEN 'sagamu' THEN 'ogun' WHEN 'ota' THEN 'ogun'
        WHEN 'benin city' THEN 'edo' WHEN 'benin' THEN 'edo' WHEN 'auchi' THEN 'edo'
        WHEN 'asaba' THEN 'delta' WHEN 'warri' THEN 'delta'
        WHEN 'awka' THEN 'anambra' WHEN 'onitsha' THEN 'anambra' WHEN 'nnewi' THEN 'anambra'
        WHEN 'owerri' THEN 'imo' WHEN 'orlu' THEN 'imo' WHEN 'okigwe' THEN 'imo'
        WHEN 'aba' THEN 'abia' WHEN 'umuahia' THEN 'abia'
        WHEN 'nsukka' THEN 'enugu' WHEN 'abakaliki' THEN 'ebonyi'
        WHEN 'uyo' THEN 'akwa ibom' WHEN 'eket' THEN 'akwa ibom' WHEN 'calabar' THEN 'cross river' WHEN 'yenagoa' THEN 'bayelsa'
        WHEN 'osogbo' THEN 'osun' WHEN 'ile-ife' THEN 'osun' WHEN 'ile ife' THEN 'osun' WHEN 'ilesa' THEN 'osun'
        WHEN 'akure' THEN 'ondo' WHEN 'ado ekiti' THEN 'ekiti' WHEN 'ado-ekiti' THEN 'ekiti'
        WHEN 'ilorin' THEN 'kwara' WHEN 'lokoja' THEN 'kogi' WHEN 'makurdi' THEN 'benue' WHEN 'jos' THEN 'plateau'
        WHEN 'lafia' THEN 'nasarawa' WHEN 'keffi' THEN 'nasarawa' WHEN 'minna' THEN 'niger' WHEN 'zaria' THEN 'kaduna'
        WHEN 'maiduguri' THEN 'borno' WHEN 'yola' THEN 'adamawa' WHEN 'jalingo' THEN 'taraba' WHEN 'damaturu' THEN 'yobe'
        WHEN 'dutse' THEN 'jigawa' WHEN 'birnin kebbi' THEN 'kebbi' WHEN 'gusau' THEN 'zamfara'
        ELSE name
    END
    FROM (SELECT regexp_replace(lower(btrim(regexp_replace(place, '\s+', ' ', 'g'))), '\s+state$', '') AS name) n
$$;

-- Worked out when it's saved, so a search only compares.
ALTER TABLE events ADD COLUMN place text NOT NULL GENERATED ALWAYS AS (place_key(city)) STORED;
ALTER TABLE vendors ADD COLUMN place text NOT NULL GENERATED ALWAYS AS (place_key(city)) STORED;

-- +goose Down
ALTER TABLE vendors DROP COLUMN place;
ALTER TABLE events DROP COLUMN place;
DROP FUNCTION place_key(text);
