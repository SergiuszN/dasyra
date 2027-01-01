-- What a call covered by a subscription would have cost at the API's prices, USD. Apart from cost, which is money
-- really spent. Null = not a subscription call, or its model has no price yet
alter table ai_usage add column list_cost REAL;
