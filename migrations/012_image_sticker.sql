-- QQ reports stickers as image segments. Keep that distinction so group
-- prompts can say [表情包: ...] instead of `[图片: ...]`, and so the VLM
-- captioner can be told which kind of image it is looking at.
ALTER TABLE image_assets ADD COLUMN sticker INTEGER NOT NULL DEFAULT 0;
