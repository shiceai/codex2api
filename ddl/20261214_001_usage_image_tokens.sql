-- 用量记录补一项，生图、改图按它计价：image_tokens 是输入里图片的部分（含在 prompt_tokens 里，图片输入和文字输入单价不同），
-- 生成文本的记录为 0。
ALTER TABLE usage_records ADD COLUMN image_tokens INTEGER NOT NULL DEFAULT 0;
